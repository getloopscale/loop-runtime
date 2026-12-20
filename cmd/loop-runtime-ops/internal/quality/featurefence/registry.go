// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package featurefence

// registry is the deny-by-default map of api/internal. Every top-level directory
// holding Go code must be here, so a new one is a decision rather than a
// discovery.
var registry = map[string]Entry{
	// ── features ────────────────────────────────────────────────────────────
	"audit":          {Kind: Feature},
	"auth":           {Kind: Feature},
	"billing":        {Kind: Feature},
	"bootstrap":      {Kind: Feature},
	"builds":         {Kind: Feature, Deps: []string{"release", "scaling"}},
	"domains":        {Kind: Feature},
	"environments":   {Kind: Feature},
	"health":         {Kind: Feature},
	"integrations":   {Kind: Feature},
	"logs":           {Kind: Feature},
	"metering":       {Kind: Feature, Deps: []string{"placement"}},
	"placement":      {Kind: Feature},
	"preview":        {Kind: Feature},
	"projectmetrics": {Kind: Feature},
	"projects":       {Kind: Feature},
	"release":        {Kind: Feature, Deps: []string{"placement"}},
	// Deletes tenant image repositories of deleted projects and teams (#1018).
	"registrycleanup": {Kind: Feature},
	"repositories":    {Kind: Feature},
	"scaling":         {Kind: Feature},
	"secrets":         {Kind: Feature},
	"source":          {Kind: Feature},
	"status":          {Kind: Feature},
	"teams":           {Kind: Feature},
	"tenants":         {Kind: Feature},
	"timeline":        {Kind: Feature},
	"version":         {Kind: Feature},

	// ── shared kernel ───────────────────────────────────────────────────────
	"archive":              {Kind: Kernel},
	"config":               {Kind: Kernel},
	"correlation":          {Kind: Kernel},
	"db":                   {Kind: Kernel, Deps: []string{"metrics", "ports", "projectstatus"}},
	"deploycontracts":      {Kind: Kernel, Deps: []string{"db", "manifests", "ports"}},
	"events":               {Kind: Kernel},
	"gitclient":            {Kind: Kernel},
	"github":               {Kind: Kernel, Deps: []string{"archive", "gitclient", "metrics", "ports"}},
	"gitops":               {Kind: Kernel, Deps: []string{"deploycontracts", "gitclient", "metrics"}},
	"httpio":               {Kind: Kernel},
	"k8s":                  {Kind: Kernel, Deps: []string{"metrics", "ports"}},
	"leader":               {Kind: Kernel, Deps: []string{"db"}},
	"lock":                 {Kind: Kernel, Deps: []string{"db", "deploycontracts", "metrics"}},
	"manifests":            {Kind: Kernel},
	"metrics":              {Kind: Kernel, Deps: []string{"surfaces"}},
	"middleware":           {Kind: Kernel, Deps: []string{"metrics", "ports"}},
	"objectstore":          {Kind: Kernel},
	"orchestrationbreaker": {Kind: Kernel, Deps: []string{"deploycontracts", "metrics"}},
	"pagination":           {Kind: Kernel},
	"plantier":             {Kind: Kernel},
	"ports":                {Kind: Kernel},
	"processing":           {Kind: Kernel, Deps: []string{"db"}},
	"projectstatus":        {Kind: Kernel},
	"routestest":           {Kind: Kernel, Deps: []string{"middleware"}, TestOnlyLeaf: true},
	"scrub":                {Kind: Kernel},
	"sse":                  {Kind: Kernel, Deps: []string{"db", "metrics", "middleware", "ports"}},
	"surfaces":             {Kind: Kernel},
	"tracing":              {Kind: Kernel},
	"validation":           {Kind: Kernel},

	// ── composition roots ───────────────────────────────────────────────────
	"server":          {Kind: Composition},
	"backgroundloops": {Kind: Composition},

	// ── tests about the tree ────────────────────────────────────────────────
	"archtest": {Kind: TestOnly},
	"contract": {Kind: TestOnly, Deps: []string{"httpio", "version"}},
}
