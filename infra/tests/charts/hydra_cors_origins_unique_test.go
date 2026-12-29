package charts

import (
	"testing"
)

// Hydra refuses to start when serve.public.cors.allowed_origins repeats an origin ("items at
// index 0 and 1 are equal"), and an environment whose dashboard is served from the auth UI's
// host gives the same origin twice. No environment may render a repeated origin.
func TestHydraCORSOriginsAreUnique(t *testing.T) {
	judged := 0
	for _, env := range helmfileEnvironments(t) {
		if !installsRelease(t, "core.helmfile.yaml.gotmpl", env, "ory-hydra") {
			continue
		}
		judged++
		t.Run(env, func(t *testing.T) {
			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "ory-hydra", uniqueEnvOutputs(env)...)
			origins := anyStrings(dig(values, "hydra", "config", "serve", "public", "cors", "allowed_origins"))
			if len(origins) == 0 {
				t.Fatal("ory-hydra allows no CORS origin, so this test judged nothing")
			}
			seen := map[string]bool{}
			for _, origin := range origins {
				if seen[origin] {
					t.Errorf("ory-hydra lists the CORS origin %s twice in %v, and Hydra refuses that config", origin, origins)
				}
				seen[origin] = true
			}
		})
	}
	if judged == 0 {
		t.Fatal("no environment installs ory-hydra, so this test judged nothing")
	}
}
