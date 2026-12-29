// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AuditSource is where the audit log is read from: the API server's log file on kind
// (AuditFile), the control plane `audit` log stream in CloudWatch Logs on EKS. Both hold the
// API server's audit events as JSON, one event per line or per log event.
//
// Contract of a source, which ScannedAuditLog relies on:
//   - Scan returns every event the source holds whose raw JSON contains term and that keep
//     accepts. A source may match term loosely (a CloudWatch filter pattern) because keep
//     decides; it must not miss an event that contains term.
//   - A source that cannot be read returns an error, never an empty answer: empty means the
//     source holds no such event yet, and the barrier then keeps the attempt pending (fail
//     closed). A late source, such as CloudWatch, is not an error.
//   - Events are decoded with DecodeAuditEvent, so every source yields the same AuditEvent.
type AuditSource interface {
	Scan(ctx context.Context, term string, keep func(AuditEvent) bool) ([]AuditEvent, error)
}

// ScannedAuditLog is the AuditLog of every source: it finds the events by Audit-ID and by
// annotation key the same way whatever the source is.
type ScannedAuditLog struct {
	Source AuditSource
}

var _ AuditLog = ScannedAuditLog{}

// Events returns the events the API server logged for one Audit-ID.
func (l ScannedAuditLog) Events(ctx context.Context, auditID string) ([]AuditEvent, error) {
	if auditID == "" {
		return nil, fmt.Errorf("barrier: an audit lookup needs an Audit-ID")
	}
	return l.Source.Scan(ctx, auditID, func(ev AuditEvent) bool { return ev.AuditID == auditID })
}

// Annotated returns every event, at every stage, of the requests whose audit event carries the
// annotation key. The annotation is only on the stages after admission, so the requests are
// found by it and their events then by Audit-ID.
func (l ScannedAuditLog) Annotated(ctx context.Context, key string) ([]AuditEvent, error) {
	if key == "" {
		return nil, fmt.Errorf("barrier: an audit lookup needs an annotation key")
	}
	annotated, err := l.Source.Scan(ctx, key, func(ev AuditEvent) bool { _, ok := ev.Annotations[key]; return ok })
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, ev := range annotated {
		if !slices.Contains(ids, ev.AuditID) {
			ids = append(ids, ev.AuditID)
		}
	}
	var events []AuditEvent
	for _, id := range ids {
		of, err := l.Events(ctx, id)
		if err != nil {
			return nil, err
		}
		events = append(events, of...)
	}
	return events, nil
}

// rawAuditEvent is the part of an audit.k8s.io/v1 Event the barrier reads.
type rawAuditEvent struct {
	AuditID string `json:"auditID"`
	Stage   string `json:"stage"`
	Verb    string `json:"verb"`
	User    struct {
		Username string `json:"username"`
	} `json:"user"`
	// ImpersonatedUser is the user a request was made as by impersonation: the user the
	// barrier fenced.
	ImpersonatedUser *struct {
		Username string `json:"username"`
	} `json:"impersonatedUser"`
	ObjectRef struct {
		APIGroup    string `json:"apiGroup"`
		Resource    string `json:"resource"`
		Subresource string `json:"subresource"`
		Namespace   string `json:"namespace"`
		Name        string `json:"name"`
	} `json:"objectRef"`
	ResponseStatus struct {
		Code    int                 `json:"code"`
		Reason  metav1.StatusReason `json:"reason"`
		Message string              `json:"message"`
		Details *struct {
			Causes []metav1.StatusCause `json:"causes"`
		} `json:"details"`
	} `json:"responseStatus"`
	Annotations map[string]string `json:"annotations"`
}

// DecodeAuditEvent decodes one audit.k8s.io/v1 Event, as the API server writes it to its log
// file and as EKS delivers it to CloudWatch Logs. An event without an Audit-ID or a stage is
// not an audit event, and is refused.
func DecodeAuditEvent(raw []byte) (AuditEvent, error) {
	var r rawAuditEvent
	if err := json.Unmarshal(raw, &r); err != nil {
		return AuditEvent{}, fmt.Errorf("barrier: decode an audit event: %w", err)
	}
	if r.AuditID == "" || r.Stage == "" {
		return AuditEvent{}, fmt.Errorf("barrier: an audit event without auditID or stage")
	}
	user := r.User.Username
	if r.ImpersonatedUser != nil && r.ImpersonatedUser.Username != "" {
		user = r.ImpersonatedUser.Username
	}
	var causes []metav1.StatusCause
	if d := r.ResponseStatus.Details; d != nil {
		causes = d.Causes
	}
	return AuditEvent{
		AuditID: r.AuditID, Stage: r.Stage, Verb: r.Verb, APIGroup: r.ObjectRef.APIGroup,
		Resource: r.ObjectRef.Resource, Subresource: r.ObjectRef.Subresource, Namespace: r.ObjectRef.Namespace,
		Name: r.ObjectRef.Name, Code: r.ResponseStatus.Code, Reason: r.ResponseStatus.Reason,
		Message: r.ResponseStatus.Message, Causes: causes,
		User: user, Annotations: r.Annotations,
	}, nil
}

// AuditFile is the API server's audit log file, as kube-apiserver writes it with
// --audit-log-path (the kind cell's install.sh), and the files it rotated it to: with no
// --audit-log-maxsize the API server rotates at 100 MiB, to <name>-<time><ext> beside it.
type AuditFile struct {
	Path string
}

// Scan reads the rotated files, then the current one. A line that holds term but is not an
// audit event fails the scan: a log the barrier cannot read is not an empty one.
func (f AuditFile) Scan(ctx context.Context, term string, keep func(AuditEvent) bool) ([]AuditEvent, error) {
	ext := filepath.Ext(f.Path)
	stem := strings.TrimSuffix(filepath.Base(f.Path), ext) + "-"
	// os.ReadDir, not filepath.Glob: a directory that cannot be listed is an error, not one
	// without rotated files.
	entries, err := os.ReadDir(filepath.Dir(f.Path))
	if err != nil {
		return nil, fmt.Errorf("barrier: list the rotated audit logs of %s: %w", f.Path, err)
	}
	var rotated []string
	for _, e := range entries {
		if n := e.Name(); !e.IsDir() && strings.HasPrefix(n, stem) && strings.HasSuffix(n, ext) {
			rotated = append(rotated, filepath.Join(filepath.Dir(f.Path), n))
		}
	}
	sort.Strings(rotated)
	var events []AuditEvent
	for _, path := range append(rotated, f.Path) {
		found, err := scanAuditFile(ctx, path, term, keep)
		if err != nil {
			return nil, err
		}
		events = append(events, found...)
	}
	return events, nil
}

func scanAuditFile(ctx context.Context, path, term string, keep func(AuditEvent) bool) ([]AuditEvent, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("barrier: open the audit log: %w", err)
	}
	defer file.Close()
	var events []AuditEvent
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !bytes.Contains(sc.Bytes(), []byte(term)) {
			continue
		}
		ev, err := DecodeAuditEvent(sc.Bytes())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if keep(ev) {
			events = append(events, ev)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("barrier: read the audit log %s: %w", path, err)
	}
	return events, nil
}
