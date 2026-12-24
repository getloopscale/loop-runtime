// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/getloopscale/loop-runtime/pkg/buildisolation"
)

// How a build is kept apart from the platform (#1376), read from the build cluster: where each
// pod of the build ran, as whom, under which seccomp profile and with which token, and what else
// runs on the build pool's nodes.

// BuildIsolationProbeScript is the probe app's build script for the isolation step. It runs as
// tenant code in the build's build step and prints one line, BuildIsolationProbeMarker followed
// by what it found: whether a Kubernetes or IRSA token is mounted, and whether the instance
// metadata service, the build cluster's Loki and the npm registry accept a connection. It always
// exits 0, so the build goes on whatever it finds.
const BuildIsolationProbeScript = `node -e "const fs=require('fs'),net=require('net');` +
	`const has=p=>fs.existsSync(p)?'present':'absent';` +
	`const dial=(host,port)=>new Promise(done=>{const s=net.connect({host,port,timeout:4000});` +
	`s.on('connect',()=>{s.destroy();done('open')});s.on('timeout',()=>{s.destroy();done('closed')});s.on('error',()=>done('closed'))});` +
	`(async()=>{const imds=await dial('169.254.169.254',80);const loki=await dial('loki.monitoring.svc.cluster.local',3100);` +
	`const internet=await dial('registry.npmjs.org',443);` +
	`console.log('` + BuildIsolationProbeMarker + ` k8s-token='+has('/var/run/secrets/kubernetes.io/serviceaccount/token')+` +
	`' aws-token='+has('/var/run/secrets/eks.amazonaws.com/serviceaccount/token')+' imds='+imds+' loki='+loki+' internet='+internet)})()"`

// BuildIsolationProbeMarker starts the line the probe prints.
const BuildIsolationProbeMarker = "loopscale-build-probe"

// BuildIsolationProbeWant is what the probe must find from a step that runs tenant code.
const BuildIsolationProbeWant = BuildIsolationProbeMarker + " k8s-token=absent aws-token=absent imds=closed loki=closed internet=open"

// BuildPod is one pod of a build's Workflow, as the isolation check reads it.
type BuildPod struct {
	Name, Step, Node, ServiceAccount string
	NodeOnPool                       bool
	Labels, Annotations              map[string]string
	AutomountToken                   *bool
	MainSeccomp                      map[string]string
	MainMountsToken                  bool
	MountsWorkspace                  bool
	// Phase is the pod's phase when it was read: Pending, Running, Succeeded or Failed.
	Phase string
}

// requiredBuildSteps are the steps of a node app's build whose pods the check must have seen.
var requiredBuildSteps = []string{"install-deps", "build-apps", "build-image-", "sign-"}

// tenantCodeStep matches the steps that run tenant code, by the template name Argo records.
var tenantCodeStep = regexp.MustCompile(`^(validate-workspace|install-deps|build-apps|security-scan|generate-dockerfile|build-image-)`)

type podList struct {
	Items []struct {
		Metadata struct {
			Name            string            `json:"name"`
			Namespace       string            `json:"namespace"`
			Labels          map[string]string `json:"labels"`
			Annotations     map[string]string `json:"annotations"`
			OwnerReferences []struct {
				Kind string `json:"kind"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
		Spec struct {
			NodeName                     string `json:"nodeName"`
			ServiceAccountName           string `json:"serviceAccountName"`
			AutomountServiceAccountToken *bool  `json:"automountServiceAccountToken"`
			Containers                   []struct {
				Name            string `json:"name"`
				SecurityContext struct {
					SeccompProfile map[string]string `json:"seccompProfile"`
				} `json:"securityContext"`
				VolumeMounts []struct {
					Name      string `json:"name"`
					MountPath string `json:"mountPath"`
				} `json:"volumeMounts"`
			} `json:"containers"`
		} `json:"spec"`
	} `json:"items"`
}

// BuildPodsOf reads the pods of a build's Workflow and the build pool's nodes.
func BuildPodsOf(ctx context.Context, kubectl Kubectl, buildContext, buildID string) ([]BuildPod, error) {
	if buildContext == "" {
		return nil, fmt.Errorf("no build cluster to read build %s from: set %s to its kubectl context", buildID, BuildContextEnv)
	}
	workflow, err := kubectl(ctx, "--context", buildContext, "-n", "argo", "get", "workflows",
		"-l", "runtime.getloopscale.com/build-id="+buildID, "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return nil, err
	}
	if workflow == "" || strings.Contains(workflow, " ") {
		return nil, fmt.Errorf("build %s has Workflows %q on %s, want one", buildID, workflow, buildContext)
	}
	pool, err := BuildPoolNodes(ctx, kubectl, buildContext)
	if err != nil {
		return nil, err
	}
	out, err := kubectl(ctx, "--context", buildContext, "-n", "argo", "get", "pods",
		"-l", "workflows.argoproj.io/workflow="+workflow, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list podList
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("read the pods of Workflow %s: %w", workflow, err)
	}
	var pods []BuildPod
	for _, item := range list.Items {
		pod := BuildPod{
			Name: item.Metadata.Name, Node: item.Spec.NodeName, ServiceAccount: item.Spec.ServiceAccountName,
			NodeOnPool: pool[item.Spec.NodeName], Labels: item.Metadata.Labels, Annotations: item.Metadata.Annotations,
			AutomountToken: item.Spec.AutomountServiceAccountToken, Phase: item.Status.Phase,
		}
		// Argo records the step's template; the node name ends in the task name.
		pod.Step = item.Metadata.Annotations["workflows.argoproj.io/node-name"]
		if i := strings.LastIndex(pod.Step, "."); i >= 0 {
			pod.Step = pod.Step[i+1:]
		}
		for _, c := range item.Spec.Containers {
			if c.Name != "main" {
				continue
			}
			pod.MainSeccomp = c.SecurityContext.SeccompProfile
			for _, m := range c.VolumeMounts {
				if strings.HasPrefix(m.MountPath, "/var/run/secrets/kubernetes.io/serviceaccount") {
					pod.MainMountsToken = true
				}
				if m.Name == "workspace" {
					pod.MountsWorkspace = true
				}
			}
		}
		pods = append(pods, pod)
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("Workflow %s of build %s has no pod left on %s", workflow, buildID, buildContext)
	}
	return pods, nil
}

// BuildPoolNodes returns the nodes labelled as the build pool, each checked for its taint.
func BuildPoolNodes(ctx context.Context, kubectl Kubectl, buildContext string) (map[string]bool, error) {
	out, err := kubectl(ctx, "--context", buildContext, "get", "nodes", "-l", buildisolation.PoolLabelKey+"="+buildisolation.PoolUntrusted, "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Taints []struct {
					Key, Value, Effect string
				} `json:"taints"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("read the build pool's nodes: %w", err)
	}
	pool := map[string]bool{}
	for _, n := range list.Items {
		tainted := false
		for _, t := range n.Spec.Taints {
			if t.Key == buildisolation.PoolTaintKey && t.Value == buildisolation.PoolUntrusted && t.Effect == "NoSchedule" {
				tainted = true
			}
		}
		if !tainted {
			return nil, fmt.Errorf("node %s is in the build pool without the taint %s=%s:NoSchedule, so the platform may land there", n.Metadata.Name, buildisolation.PoolTaintKey, buildisolation.PoolUntrusted)
		}
		pool[n.Metadata.Name] = true
	}
	if len(pool) == 0 {
		return nil, fmt.Errorf("no node of the build cluster is labelled %s=%s", buildisolation.PoolLabelKey, buildisolation.PoolUntrusted)
	}
	return pool, nil
}

// BuildIsolationViolations lists what in a build's pods breaks the isolation, or nothing.
func BuildIsolationViolations(pods []BuildPod) []string {
	var v []string
	tenant, signed := 0, 0
	for _, p := range pods {
		switch {
		case tenantCodeStep.MatchString(p.Step):
			tenant++
			if !p.NodeOnPool {
				v = append(v, fmt.Sprintf("%s (%s) ran tenant code on %s, outside the build pool", p.Step, p.Name, p.Node))
			}
			if p.ServiceAccount != buildisolation.UntrustedServiceAccount {
				v = append(v, fmt.Sprintf("%s ran tenant code as %s, want %s", p.Step, p.ServiceAccount, buildisolation.UntrustedServiceAccount))
			}
			if p.Labels[buildisolation.TrustLabelKey] != buildisolation.TrustUntrusted {
				v = append(v, fmt.Sprintf("%s carries no label %s=%s, so the tenant egress policy does not select it", p.Step, buildisolation.TrustLabelKey, buildisolation.TrustUntrusted))
			}
			if p.AutomountToken == nil || *p.AutomountToken || p.MainMountsToken {
				v = append(v, fmt.Sprintf("%s mounts a Kubernetes token into the container that runs tenant code", p.Step))
			}
			want := map[string]string{"type": "RuntimeDefault"}
			if strings.HasPrefix(p.Step, "build-image-") {
				want = map[string]string{"type": "Localhost", "localhostProfile": buildisolation.BuildKitSeccompProfile}
			}
			if fmt.Sprint(p.MainSeccomp) != fmt.Sprint(want) {
				v = append(v, fmt.Sprintf("%s ran under seccomp %v, want %v", p.Step, p.MainSeccomp, want))
			}
			for key, value := range p.Annotations {
				if strings.HasPrefix(key, "container.apparmor.security.beta.kubernetes.io/") && value == "unconfined" {
					v = append(v, fmt.Sprintf("%s asks to leave AppArmor confinement (%s)", p.Step, key))
				}
			}
		case strings.HasPrefix(p.Step, "sign-"):
			signed++
			if p.NodeOnPool {
				v = append(v, fmt.Sprintf("%s signed on %s, a node of the build pool, beside tenant code", p.Step, p.Node))
			}
			if p.MountsWorkspace {
				v = append(v, fmt.Sprintf("%s mounts the workspace tenant code wrote", p.Step))
			}
		}
	}
	if tenant == 0 || signed == 0 {
		v = append(v, fmt.Sprintf("the build has %d pods that ran tenant code and %d signing pods, want at least one of each", tenant, signed))
	}
	for _, step := range requiredBuildSteps {
		seen := false
		for _, p := range pods {
			seen = seen || strings.HasPrefix(p.Step, step)
		}
		if !seen {
			v = append(v, fmt.Sprintf("no pod of step %s was seen, so its isolation was not checked", step))
		}
	}
	sort.Strings(v)
	return v
}

// PlatformPodsOnBuildPool lists the pods on the build pool's nodes that neither belong to a build
// nor are a node's agent (a DaemonSet's pod).
func PlatformPodsOnBuildPool(ctx context.Context, kubectl Kubectl, buildContext string) ([]string, error) {
	pool, err := BuildPoolNodes(ctx, kubectl, buildContext)
	if err != nil {
		return nil, err
	}
	var strays []string
	for node := range pool {
		out, err := kubectl(ctx, "--context", buildContext, "get", "pods", "-A", "--field-selector", "spec.nodeName="+node, "-o", "json")
		if err != nil {
			return nil, err
		}
		var list podList
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			return nil, fmt.Errorf("read the pods on %s: %w", node, err)
		}
		for _, item := range list.Items {
			if item.Metadata.Namespace == "argo" && item.Metadata.Labels["workflows.argoproj.io/workflow"] != "" {
				continue
			}
			agent := false
			for _, o := range item.Metadata.OwnerReferences {
				if o.Kind == "DaemonSet" {
					agent = true
				}
			}
			if !agent {
				strays = append(strays, item.Metadata.Namespace+"/"+item.Metadata.Name+" on "+node)
			}
		}
	}
	sort.Strings(strays)
	return strays, nil
}

// BuildIsolationProbeLine returns the probe's line from a step's log, or "".
func BuildIsolationProbeLine(log string) string {
	for _, line := range strings.Split(log, "\n") {
		// npm echoes the script first, marker included, on a line of its own that starts with ">".
		if line = strings.TrimSpace(line); strings.HasPrefix(line, BuildIsolationProbeMarker+" ") {
			return line
		}
	}
	return ""
}

// BuildIsolationCollector gathers a build's pods while the build runs: Argo deletes each pod five
// minutes after it completes, so a slow build has lost its first pods by the time it succeeds.
type BuildIsolationCollector struct {
	pods  map[string]BuildPod
	Probe string
	Err   error
}

// Observe reads the build's pods once and keeps every pod it has seen, at its latest state. It
// reads the probe's line from the build step's log once that pod has succeeded. An error is kept
// for the check, and the reads go on: a pod that is not there yet is not an error.
func (c *BuildIsolationCollector) Observe(ctx context.Context, kubectl Kubectl, buildContext, buildID string) {
	if c.pods == nil {
		c.pods = map[string]BuildPod{}
	}
	pods, err := BuildPodsOf(ctx, kubectl, buildContext, buildID)
	if err != nil {
		if strings.Contains(err.Error(), "has no pod left") || strings.Contains(err.Error(), "want one") {
			return // the Workflow or its first pod is not there yet
		}
		c.Err = err
		return
	}
	c.Err = nil
	for _, p := range pods {
		c.pods[p.Name] = p
		if c.Probe == "" && strings.HasPrefix(p.Step, "build-apps") && p.Phase == "Succeeded" {
			log, err := kubectl(ctx, "--context", buildContext, "-n", "argo", "logs", p.Name, "-c", "main")
			if err != nil {
				c.Err = fmt.Errorf("read the log of %s: %w", p.Name, err)
				return
			}
			c.Probe = BuildIsolationProbeLine(log)
		}
	}
}

// Pods returns every pod the collector has seen, by name.
func (c *BuildIsolationCollector) Pods() []BuildPod {
	names := make([]string, 0, len(c.pods))
	for name := range c.pods {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]BuildPod, 0, len(names))
	for _, name := range names {
		out = append(out, c.pods[name])
	}
	return out
}
