// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package descriptor reads loopscale.yaml, the deploy descriptor at the root of a
// project, under the one schema a deploy from GitHub and the loopscale CLI share
// (loopscale.schema.json, version 1).
//
// A descriptor is refused, never repaired: a field the schema does not declare, a
// value of the wrong type or out of its bounds, and a broken rule between fields
// each come back as a Problem that names the field. loop-cli carries a byte for
// byte copy of the schema and of testdata/corpus, and its validator reports the
// same problems with the same words for every case of the corpus. A change here
// is a change of that contract: make it in loop-cli too.
package descriptor

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// SchemaJSON is the JSON Schema of the descriptor.
//
//go:embed loopscale.schema.json
var SchemaJSON []byte

// MaxBytes bounds the descriptor. A real one is a few hundred bytes.
const MaxBytes = 1 << 20

// Defaults the schema documents and both readers apply.
const (
	DefaultType           = "server"
	DefaultPath           = "."
	DefaultPort           = 8080
	DefaultHealthcheck    = "/health"
	DefaultAutoscalingMin = 1
	DefaultAutoscalingMax = 3
	DefaultTargetCPU      = 80
)

// The app types. A run is a program a workflow starts, once per request; a deploy only
// makes it available (phase 6.1 of #1062).
const (
	TypeServer = "server"
	TypeWorker = "worker"
	TypeRun    = "run"
)

// Descriptor is a descriptor that passed the schema and the rules, with the
// defaults applied.
type Descriptor struct {
	Version int            `json:"version"`
	Project string         `json:"project"`
	Apps    map[string]App `json:"apps"`
}

// App is one app of a descriptor, with the defaults applied.
type App struct {
	Runtime     string `json:"runtime"`
	Start       string `json:"start"`
	Type        string `json:"type"`
	Path        string `json:"path"`
	Port        int    `json:"port"` // 0 for a worker and a run
	Healthcheck string `json:"healthcheck"` // empty for a run, which is not probed
	// Timeout is the most seconds a run may take; 0 for a server and a worker.
	Timeout int `json:"timeout"`
	// Replicas is the fixed count the app declares; 0 when it declares none, and
	// the platform picks the count, or when it declares autoscaling instead.
	Replicas    int          `json:"replicas"`
	Autoscaling *Autoscaling `json:"autoscaling"`
	// Secrets names the project secrets the app needs; empty when it names none.
	Secrets []string `json:"secrets"`
}

// Autoscaling is the replica range of an app, with the defaults applied.
type Autoscaling struct {
	Min       int `json:"min"`
	Max       int `json:"max"`
	TargetCPU int `json:"targetCPU"`
}

// Problem is one reason a descriptor is refused. Field is the path of the field,
// as apps.web.port; empty for the document itself.
type Problem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (p Problem) String() string {
	field := p.Field
	if field == "" {
		field = "document"
	}
	return field + ": " + p.Message
}

// Error says why a descriptor is refused: Reason when it could not be read as
// YAML at all, Problems otherwise, sorted by field.
type Error struct {
	Reason   string
	Problems []Problem
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts[i] = p.String()
	}
	return "is invalid: " + strings.Join(parts, "; ")
}

// Parse reads a descriptor. The error is always an *Error.
func Parse(content []byte) (*Descriptor, error) {
	if len(content) > MaxBytes {
		return nil, &Error{Reason: fmt.Sprintf("is larger than %d bytes", MaxBytes)}
	}
	instance, err := decodeYAML(content)
	if err != nil {
		return nil, &Error{Reason: "is not valid YAML: " + err.Error()}
	}
	if problems := nonFiniteNumbers(instance, nil); len(problems) > 0 {
		return nil, &Error{Problems: sortProblems(problems)}
	}
	problems, err := validate(instance)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, &Error{Problems: sortProblems(problems)}
	}
	raw, err := decodeTyped(instance)
	if err != nil {
		return nil, err
	}
	if problems := checkRules(raw); len(problems) > 0 {
		return nil, &Error{Problems: sortProblems(problems)}
	}
	return raw.resolve(), nil
}

// rawDescriptor is the descriptor as written: a field it leaves out is nil.
type rawDescriptor struct {
	Version *int              `json:"version"`
	Project string            `json:"project"`
	Apps    map[string]rawApp `json:"apps"`
}

type rawApp struct {
	Runtime     string          `json:"runtime"`
	Start       string          `json:"start"`
	Type        string          `json:"type"`
	Path        string          `json:"path"`
	Port        *int            `json:"port"`
	Healthcheck string          `json:"healthcheck"`
	Timeout     *int            `json:"timeout"`
	Replicas    *int            `json:"replicas"`
	Autoscaling *rawAutoscaling `json:"autoscaling"`
	Secrets     []string        `json:"secrets"`
}

type rawAutoscaling struct {
	Min       *int `json:"min"`
	Max       *int `json:"max"`
	TargetCPU *int `json:"targetCPU"`
}

// decodeTyped moves an instance that passed the schema into the typed
// descriptor. The schema already refused an unknown field or a wrong type; the
// strict decoder keeps the Go types from drifting from it.
func decodeTyped(instance any) (*rawDescriptor, error) {
	encoded, err := json.Marshal(instance)
	if err != nil {
		return nil, fmt.Errorf("descriptor: encode the validated document: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var raw rawDescriptor
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("descriptor: the schema accepted a document the Go types refuse: %w", err)
	}
	return &raw, nil
}

func (r *rawDescriptor) resolve() *Descriptor {
	d := &Descriptor{Version: 1, Project: r.Project, Apps: make(map[string]App, len(r.Apps))}
	if r.Version != nil {
		d.Version = *r.Version
	}
	for name, a := range r.Apps {
		app := App{Runtime: a.Runtime, Start: a.Start, Type: a.Type, Path: a.Path, Healthcheck: a.Healthcheck, Secrets: []string{}}
		app.Secrets = append(app.Secrets, a.Secrets...)
		if app.Type == "" {
			app.Type = DefaultType
		}
		if app.Path == "" {
			app.Path = DefaultPath
		}
		if app.Type == TypeRun {
			app.Timeout = *a.Timeout // checkRules refused a run without one
		} else if app.Healthcheck == "" {
			app.Healthcheck = DefaultHealthcheck
		}
		if app.Type == DefaultType {
			app.Port = DefaultPort
			if a.Port != nil {
				app.Port = *a.Port
			}
		}
		if a.Autoscaling != nil {
			min, max := a.Autoscaling.effective()
			app.Autoscaling = &Autoscaling{Min: min, Max: max, TargetCPU: intOr(a.Autoscaling.TargetCPU, DefaultTargetCPU)}
		} else if a.Replicas != nil {
			app.Replicas = *a.Replicas
		}
		d.Apps[name] = app
	}
	return d
}

func (a *rawAutoscaling) effective() (min, max int) {
	return intOr(a.Min, DefaultAutoscalingMin), intOr(a.Max, DefaultAutoscalingMax)
}

func intOr(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}

// checkRules applies the rules between fields that the schema does not express.
// loop-cli applies the same rules with the same words.
func checkRules(r *rawDescriptor) []Problem {
	var problems []Problem
	for _, name := range sortedKeys(r.Apps) {
		a := r.Apps[name]
		at := fieldPath([]string{"apps", name})
		worker := a.Type == TypeWorker
		if a.Type == TypeRun {
			problems = append(problems, runRules(at, a)...)
		} else if a.Timeout != nil {
			problems = append(problems, Problem{at + ".timeout", "only a run takes a timeout; remove timeout or set type: run"})
		}
		if worker && a.Port != nil {
			problems = append(problems, Problem{at + ".port", "a worker receives no traffic and takes no port; remove port or set type: server"})
		}
		if dup := repeated(a.Secrets); dup != "" {
			problems = append(problems, Problem{at + ".secrets", "must not repeat an entry, got " + quote(dup) + " twice"})
		}
		if a.Replicas != nil && a.Autoscaling != nil {
			problems = append(problems, Problem{at, "replicas and autoscaling exclude each other; keep replicas for a fixed count or autoscaling for a range"})
		}
		if a.Autoscaling == nil {
			continue
		}
		min, max := a.Autoscaling.effective()
		if max < min {
			problems = append(problems, Problem{at + ".autoscaling", fmt.Sprintf("max (%s) must be at least min (%s)",
				declared(max, a.Autoscaling.Max), declared(min, a.Autoscaling.Min))})
		}
		if worker && min == 0 {
			problems = append(problems, Problem{at + ".autoscaling.min", "a worker cannot scale to zero, because no request wakes it; set min to 1 or more"})
		}
	}
	return problems
}

// runRules are the rules of a run: it stops after its timeout, and it is one program a
// workflow starts, so it takes no traffic, no probe and no replica count.
func runRules(at string, a rawApp) []Problem {
	var problems []Problem
	if a.Timeout == nil {
		problems = append(problems, Problem{at + ".timeout", "a run stops after timeout seconds, so it needs one; set timeout from 1 to 86400"})
	}
	if a.Port != nil {
		problems = append(problems, Problem{at + ".port", "a run receives no traffic and takes no port; remove port"})
	}
	if a.Healthcheck != "" {
		problems = append(problems, Problem{at + ".healthcheck", "a run is not probed for readiness; remove healthcheck"})
	}
	if a.Replicas != nil {
		problems = append(problems, Problem{at + ".replicas", "a run starts one pod each time a workflow asks for it, not a count of replicas; remove replicas"})
	}
	if a.Autoscaling != nil {
		problems = append(problems, Problem{at + ".autoscaling", "a run starts one pod each time a workflow asks for it and does not scale; remove autoscaling"})
	}
	return problems
}

// repeated is the first entry of list that an earlier one repeats, or "".
func repeated(list []string) string {
	seen := make(map[string]bool, len(list))
	for _, v := range list {
		if seen[v] {
			return v
		}
		seen[v] = true
	}
	return ""
}

// declared names a value, and says it is the default when the field was left out.
func declared(value int, field *int) string {
	if field == nil {
		return fmt.Sprintf("%d, the default", value)
	}
	return fmt.Sprintf("%d", value)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortProblems(problems []Problem) []Problem {
	sort.SliceStable(problems, func(i, j int) bool {
		if problems[i].Field != problems[j].Field {
			return problems[i].Field < problems[j].Field
		}
		return problems[i].Message < problems[j].Message
	})
	return problems
}

// errNotDescriptor wraps a failure of the validator itself, which is a bug here
// and never the user's.
var errNotDescriptor = errors.New("descriptor: validator failure")
