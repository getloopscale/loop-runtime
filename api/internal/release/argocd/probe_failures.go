// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argocd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
)

var _ deploycontracts.WorkloadDiagnostics = (*SyncClient)(nil)

type treeRef struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

type treeNode struct {
	treeRef
	ParentRefs []treeRef `json:"parentRefs"`
}

type podEvent struct {
	Reason         string `json:"reason"`
	Message        string `json:"message"`
	Count          int    `json:"count"`
	InvolvedObject struct {
		FieldPath string `json:"fieldPath"`
	} `json:"involvedObject"`
	FirstTimestamp *time.Time `json:"firstTimestamp"`
	LastTimestamp  *time.Time `json:"lastTimestamp"`
	EventTime      *time.Time `json:"eventTime"`
}

// at is when the event was last seen. Events written through the events.k8s.io
// API carry eventTime and no lastTimestamp.
func (e podEvent) at() time.Time {
	for _, t := range []*time.Time{e.LastTimestamp, e.EventTime, e.FirstTimestamp} {
		if t != nil && !t.IsZero() {
			return *t
		}
	}
	return time.Time{}
}

// container reads the container name from a fieldPath like "spec.containers{web}".
func (e podEvent) container() string {
	path := e.InvolvedObject.FieldPath
	open, end := strings.Index(path, "{"), strings.LastIndex(path, "}")
	if open < 0 || end <= open {
		return ""
	}
	return path[open+1 : end]
}

// ProbeFailures reads, through Argo CD, the Kubernetes events of the pods of
// the named workloads and returns per workload its most recent probe failure
// (reason Unhealthy) or, when no probe failed, its most recent restart
// back-off. A pod belongs to a workload through its ReplicaSet's owner in the
// Application's resource tree, not by name prefix, so "web" never takes the
// pods of "web-worker". Workloads with neither event are left out.
func (c *SyncClient) ProbeFailures(ctx context.Context, appName string, workloads []string) ([]deploycontracts.ProbeFailure, error) {
	resp, err := c.appDo(ctx, http.MethodGet, appName, "/api/v1/applications/"+url.PathEscape(appName)+"/resource-tree", nil)
	if err != nil {
		return nil, withOp("read resource tree", err)
	}
	var tree struct {
		Nodes []treeNode `json:"nodes"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&tree)
	drainAndClose(resp)
	if decodeErr != nil {
		return nil, fmt.Errorf("decode resource tree of %s: %w", appName, decodeErr)
	}

	wanted := make(map[string]bool, len(workloads))
	for _, w := range workloads {
		wanted[w] = true
	}
	// ReplicaSet uid -> the workload that owns it.
	replicaSetOwner := map[string]string{}
	for _, n := range tree.Nodes {
		if n.Kind != "ReplicaSet" {
			continue
		}
		for _, p := range n.ParentRefs {
			if (p.Kind == "Deployment" || p.Kind == "Rollout") && wanted[p.Name] {
				replicaSetOwner[n.UID] = p.Name
			}
		}
	}

	type pick struct {
		event podEvent
		found bool
	}
	probe, backOff := map[string]pick{}, map[string]pick{}
	for _, n := range tree.Nodes {
		if n.Kind != "Pod" {
			continue
		}
		workload := ""
		for _, p := range n.ParentRefs {
			if p.Kind == "ReplicaSet" {
				workload = replicaSetOwner[p.UID]
			}
		}
		if workload == "" {
			continue
		}
		events, err := c.podEvents(ctx, appName, n.treeRef)
		if err != nil {
			return nil, err
		}
		for _, e := range events {
			var picks map[string]pick
			switch e.Reason {
			case "Unhealthy":
				picks = probe
			case "BackOff":
				picks = backOff
			default:
				continue
			}
			if cur := picks[workload]; !cur.found || e.at().After(cur.event.at()) {
				picks[workload] = pick{event: e, found: true}
			}
		}
	}

	var failures []deploycontracts.ProbeFailure
	for _, w := range workloads {
		p, ok := probe[w]
		if !ok {
			p, ok = backOff[w]
		}
		if !ok {
			continue
		}
		failures = append(failures, deploycontracts.ProbeFailure{
			Workload:  w,
			Container: p.event.container(),
			Reason:    p.event.Reason,
			Message:   p.event.Message,
			Count:     p.event.Count,
		})
	}
	return failures, nil
}

// podEvents reads the Kubernetes events of one pod of the Application.
func (c *SyncClient) podEvents(ctx context.Context, appName string, pod treeRef) ([]podEvent, error) {
	q := url.Values{}
	q.Set("resourceNamespace", pod.Namespace)
	q.Set("resourceName", pod.Name)
	q.Set("resourceUID", pod.UID)
	resp, err := c.appDo(ctx, http.MethodGet, appName, "/api/v1/applications/"+url.PathEscape(appName)+"/events?"+q.Encode(), nil)
	if err != nil {
		return nil, withOp("read events of pod "+pod.Name, err)
	}
	defer drainAndClose(resp)
	var list struct {
		Items []podEvent `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode events of pod %s: %w", pod.Name, err)
	}
	return list.Items, nil
}
