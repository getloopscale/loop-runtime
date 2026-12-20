// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package gitops

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
)

// Deletes of several projects of one tenant run at once, each in its own clone of the tenant
// repository, and all but one of them have their first push refused as non-fast-forward, as
// Gitea refuses it. Every delete must still land: one that fails answers 500 and leaves the
// project's pods running (#968). The bare repository on disk refuses a stale push the way
// Gitea does.
//
// replicas is how many API replicas, each its own pusher, share the deletes: preprod runs 2 to 4.
func TestConcurrentRemovesOfOneTenantAllLand(t *testing.T) {
	for _, tc := range []struct{ writers, replicas int }{{2, 1}, {5, 1}, {10, 1}, {12, 4}} {
		writers := tc.writers
		t.Run(fmt.Sprintf("%d deletes on %d replicas", writers, tc.replicas), func(t *testing.T) {
			files := map[string]string{"production/.gitkeep": ""}
			var projects []string
			for i := range writers {
				p := fmt.Sprintf("cap%03d", i)
				projects = append(projects, p)
				files["production/"+p+"/manifests.yaml"] = "kind: ConfigMap\n"
			}
			root := newLocalRemote(t, "tn-1", files)
			var pushers []*GiteaGitOpsPusher
			for range tc.replicas {
				pushers = append(pushers, newLocalPusher(localRepoManager{root: root}, nil))
			}

			var wg sync.WaitGroup
			errs := make([]error, writers)
			start := make(chan struct{})
			for i, p := range projects {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, errs[i] = pushers[i%len(pushers)].Remove(context.Background(), deploycontracts.GitOpsRemoveOpts{TenantID: "tn-1", ProjectID: p, Environment: "production"})
				}()
			}
			close(start)
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Errorf("the delete of %s failed: %v", projects[i], err)
				}
			}
			if left := remoteFiles(t, root, "tn-1"); !slices.Equal(left, []string{"production/.gitkeep"}) {
				t.Errorf("the repository still holds %v", left)
			}
		})
	}
}
