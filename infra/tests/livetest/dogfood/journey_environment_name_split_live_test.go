// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The environment name split journey: two (project, environment) pairs of one team that
// read the same once joined with hyphens get a namespace and an Environment CR each, and
// deleting one leaves the other alone.
//
// The namespace, the Environment CR, the Argo CD Application and the app hostname used to
// join tenant, project and environment with hyphens, so `name-split/x-y` and
// `name-split-x/y` named one namespace. The second pair adopted the first one's namespace,
// and deleting either environment deleted the other's workload (#1387).
//
//	step 1  the two projects and their environments are created
//	step 2  each pair has an Environment CR of its own on core, and a namespace of its own
//	        on a cell whose labels name that pair
//	step 3  the environment of the first pair is deleted: its namespace goes, and the
//	        second pair's Environment CR and namespace stay
//	step 4  both projects are deleted
//
// No app is deployed: the collision is in the names, before any workload. A failed run
// leaves its projects for the next one to reuse.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=env-name-split
package dogfood

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// environmentSplitPair is one (project, environment) of the journey.
type environmentSplitPair struct{ project, environment string }

// environmentSplitPairs read the same once joined with hyphens: name-split-x-y.
var environmentSplitPairs = []environmentSplitPair{
	{project: "name-split", environment: "x-y"},
	{project: "name-split-x", environment: "y"},
}

const (
	environmentSplitBudget   = 15 * time.Minute
	environmentSplitConverge = 4 * time.Minute
)

var _ = Describe("Environment name split", Ordered, Label("live", "dogfood", "env-name-split"), func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		engine *Engine
		core   string
		tenant string
	)

	// environmentCR reads spec.project and spec.environment of an Environment CR on core,
	// as "<project>/<environment>", and whether its deletion has begun; found is false
	// when there is none.
	environmentCR := func(ctx context.Context, name string) (pair string, terminating, found bool, err error) {
		out, err := HostKubectl(ctx, "--context", core, "-n", platformNamespace, "get",
			"environments.runtime.getloopscale.com", name, "--ignore-not-found",
			"-o", `jsonpath={.spec.project}{"/"}{.spec.environment}{"|"}{.metadata.deletionTimestamp}`)
		if err != nil {
			return "", false, false, fmt.Errorf("read the Environment CR %s on %s: %w", name, core, err)
		}
		out = strings.TrimSpace(out)
		pair, deletion, _ := strings.Cut(out, "|")
		return pair, deletion != "", out != "", nil
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), environmentSplitBudget)
		DeferCleanup(func() { cancel() })
		env := DefaultEnv()
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "the identity's token")
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health before the journey")
		core = os.Getenv(CoreContextEnv)
		Expect(core).ToNot(BeEmpty(), "set %s: the Environment CRs are read on core", CoreContextEnv)
		Expect(CellContexts()).ToNot(BeEmpty(), "set %s to the kubectl contexts of the cells", CellContextsEnv)
		engine = NewEngine(env, jwt)
	})

	It("step 1: creates two pairs that read the same once joined with hyphens", func() {
		for _, pair := range environmentSplitPairs {
			target, err := engine.EnsureProject(ctx, pair.project)
			Expect(err).ToNot(HaveOccurred(), "step 1: create the project "+pair.project)
			Expect(target.Reused).To(BeFalse(), "step 1: the plan must allow both projects")
			if tenant == "" {
				tenant = target.TenantID
			}
			Expect(target.TenantID).To(Equal(tenant), "step 1: both projects belong to one team")
			Expect(engine.CreateEnvironment(ctx, pair.project, pair.environment)).
				To(Succeed(), "step 1: create the environment %s of %s", pair.environment, pair.project)
		}
	})

	It("step 2: gives each pair its own Environment CR and namespace", func() {
		Expect(tenant).ToNot(BeEmpty(), "step 2 needs the team of step 1")
		seen := map[string]bool{}
		for _, pair := range environmentSplitPairs {
			crName, err := naming.EnvironmentCRName(tenant, pair.project, pair.environment)
			Expect(err).ToNot(HaveOccurred())
			namespace := TenantNamespace(tenant, pair.project, pair.environment)
			Expect(seen[namespace]).To(BeFalse(), "step 2: two pairs compose the namespace %s", namespace)
			seen[namespace] = true
			want := pair.project + "/" + pair.environment

			Expect(WaitFor(ctx, "step 2: the Environment CR "+crName+" names "+want, environmentSplitConverge, pollInterval,
				func(ctx context.Context) (bool, string) {
					got, terminating, found, err := environmentCR(ctx, crName)
					switch {
					case err != nil:
						return false, err.Error()
					case !found:
						return false, "no Environment CR yet"
					case terminating:
						return false, "the Environment CR is being deleted"
					}
					return got == want, "the Environment CR names " + got
				})).To(Succeed())

			Expect(WaitFor(ctx, "step 2: the namespace "+namespace+" is labelled "+want, environmentSplitConverge, pollInterval,
				func(ctx context.Context) (bool, string) {
					held, found, err := FindEnvironmentNamespace(ctx, HostKubectl, CellContexts(), namespace)
					switch {
					case err != nil:
						return false, err.Error()
					case !found:
						return false, "no cell holds the namespace yet"
					}
					got := held.Project + "/" + held.Environment
					if held.Terminating {
						return false, held.Cell + " is deleting it"
					}
					return got == want, held.Cell + " labels it " + got
				})).To(Succeed())
			By(fmt.Sprintf("step 2: %s has the Environment CR %s and the namespace %s", want, crName, namespace))
		}
	})

	It("step 3: deleting the first pair's environment leaves the second one's alone", func() {
		Expect(tenant).ToNot(BeEmpty(), "step 3 needs the team of step 1")
		first, second := environmentSplitPairs[0], environmentSplitPairs[1]
		Expect(engine.DeleteEnvironment(ctx, first.project, first.environment)).
			To(Succeed(), "step 3: delete the environment %s of %s", first.environment, first.project)

		gone := TenantNamespace(tenant, first.project, first.environment)
		Expect(WaitFor(ctx, "step 3: the namespace "+gone+" is deleted", environmentSplitConverge, pollInterval,
			func(ctx context.Context) (bool, string) {
				held, found, err := FindEnvironmentNamespace(ctx, HostKubectl, CellContexts(), gone)
				switch {
				case err != nil:
					return false, err.Error()
				case found:
					return false, held.Cell + " still holds it"
				}
				return true, ""
			})).To(Succeed())

		kept := TenantNamespace(tenant, second.project, second.environment)
		held, found, err := FindEnvironmentNamespace(ctx, HostKubectl, CellContexts(), kept)
		Expect(err).ToNot(HaveOccurred())
		Expect(found).To(BeTrue(), "step 3: deleting %s/%s deleted the namespace %s of %s/%s",
			first.project, first.environment, kept, second.project, second.environment)
		Expect(held.Terminating).To(BeFalse(), "step 3: deleting %s/%s began the deletion of the namespace %s of %s/%s",
			first.project, first.environment, kept, second.project, second.environment)
		Expect(held.Project + "/" + held.Environment).To(Equal(second.project + "/" + second.environment))

		crName, err := naming.EnvironmentCRName(tenant, second.project, second.environment)
		Expect(err).ToNot(HaveOccurred())
		got, terminating, found, err := environmentCR(ctx, crName)
		Expect(err).ToNot(HaveOccurred())
		Expect(found).To(BeTrue(), "step 3: deleting %s/%s deleted the Environment CR %s", first.project, first.environment, crName)
		Expect(terminating).To(BeFalse(), "step 3: deleting %s/%s began the deletion of the Environment CR %s", first.project, first.environment, crName)
		Expect(got).To(Equal(second.project + "/" + second.environment))
	})

	It("step 4: deletes both projects", func() {
		var failures []error
		for _, pair := range environmentSplitPairs {
			if err := engine.DeleteProject(ctx, pair.project); err != nil {
				failures = append(failures, fmt.Errorf("step 4: delete %s: %w", pair.project, err))
			}
		}
		Expect(errors.Join(failures...)).ToNot(HaveOccurred())
	})
})
