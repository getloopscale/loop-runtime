// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// infra/staging/route-continuity.sh records, before a staging deploy, the status each tenant
// host answers and the tenant routers each Traefik replica of a cell serves, and fails the deploy
// when a host that answered stops answering, or a replica stops serving a router, after it
// (#1324). A change to the cells' Traefik that disables routes stops the deploy there rather
// than leaving the apps down.

// fakeContinuityKubectl serves the calls route-continuity.sh makes:
//   - get ingressroutes.traefik.io -A -o json prints <dir>/<context>.json;
//   - get pods (the Traefik replicas) prints <dir>/<context>.pods, empty when missing;
//   - port-forward pod/<pod> :9001 picks a port, writes <dir>/pf/<port> naming the context and
//     the pod, prints the line kubectl prints, and waits to be killed.
const fakeContinuityKubectl = `#!/usr/bin/env bash
ctx=""
args=("$@")
for (( i = 0; i < ${#args[@]}; i++ )); do
  [[ "${args[i]}" == --context ]] && ctx="${args[i+1]}"
done
case " $* " in
  *" get ingressroutes.traefik.io -A -o json "*) cat "$FAKE_DIR/$ctx.json" ;;
  *" get pods "*) cat "$FAKE_DIR/$ctx.pods" 2>/dev/null || true ;;
  *" port-forward "*)
    pod=""
    for a in "$@"; do [[ "$a" == pod/* ]] && pod=${a#pod/}; done
    mkdir -p "$FAKE_DIR/pf"
    port=$(( 20000 + $(ls "$FAKE_DIR/pf" | wc -l) ))
    echo "$ctx $pod" >"$FAKE_DIR/pf/$port"
    echo "Forwarding from 127.0.0.1:$port -> 9001"
    exec sleep 60 ;;
  *) echo "fake kubectl: unexpected $*" >&2; exit 2 ;;
esac
`

// fakeContinuityCurl answers two kinds of request.
//   - http://127.0.0.1:<port>/api/http/routers: <dir>/routers/<context>_<pod>.json, for the pod
//     the port forward on <port> reaches.
//   - GET https://<host>/: <dir>/status/<host>, which holds a status, or "cut <status>" for a
//     response cut after its headers (curl prints the status and exits 18), or "slow <seconds>
//     <status>" for one that takes that long. --max-time is honoured as curl does: 000 and exit
//     28. A missing file is a connection that fails: 000 and exit 7. Each request appends
//     "<host> <seconds since the epoch>" to <dir>/asked.
const fakeContinuityCurl = `#!/usr/bin/env bash
url="${@: -1}"
max=""
args=("$@")
for (( i = 0; i < ${#args[@]}; i++ )); do
  [[ "${args[i]}" == --max-time ]] && max="${args[i+1]}"
done
if [[ "$url" =~ ^http://127\.0\.0\.1:([0-9]+)/api/http/routers ]]; then
  read -r ctx pod <"$FAKE_DIR/pf/${BASH_REMATCH[1]}"
  cat "$FAKE_DIR/routers/${ctx}_${pod}.json" 2>/dev/null || exit 22
  exit 0
fi
host=$(sed -E 's|^https://([^/]+)/$|\1|' <<<"$url")
echo "$host $(date +%s.%N)" >>"$FAKE_DIR/asked"
[[ -r "$FAKE_DIR/status/$host" ]] || { printf 000; exit 7; }
read -r a b c <"$FAKE_DIR/status/$host"
case "$a" in
  cut) printf '%s' "$b"; exit 18 ;;
  slow)
    if [[ -n "$max" ]] && (( b > ${max%.*} )); then sleep "$max"; printf 000; exit 28; fi
    sleep "$b"; printf '%s' "$c" ;;
  *) printf '%s' "$a" ;;
esac
`

type continuityHarness struct {
	t   *testing.T
	dir string
	env []string
}

func newContinuityHarness(t *testing.T) *continuityHarness {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("infra/staging/route-continuity.sh needs jq on PATH: %v", err)
	}
	h := &continuityHarness{t: t, dir: t.TempDir(), env: []string{"ROUTE_CONTINUITY_WAIT=0", "ROUTE_CONTINUITY_INTERVAL=1"}}
	for name, body := range map[string]string{"bin/kubectl": fakeContinuityKubectl, "bin/curl": fakeContinuityCurl} {
		h.write(name, body)
		if err := os.Chmod(filepath.Join(h.dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Two tenant routes on cell-0, one with two hosts, and a platform route that is not judged.
	h.write("cell-0.json", `{"items":[
	  {"metadata":{"namespace":"loop-runtime-tn-a-shop-production","name":"shop-api"},
	   "spec":{"routes":[{"match":"Host(`+"`shop.apps.example.com`"+`)"},{"match":"Host(`+"`api.shop.example.org`"+`)"}]}},
	  {"metadata":{"namespace":"loop-runtime-tn-b-blog-production","name":"blog-web"},
	   "spec":{"routes":[{"match":"Host(`+"`blog.apps.example.com`"+`)"}]}},
	  {"metadata":{"namespace":"loop-runtime-edge-canary","name":"edge-canary"},
	   "spec":{"routes":[{"match":"Host(`+"`edge-canary.example.com`"+`)"}]}}
	]}`)
	return h
}

func (h *continuityHarness) write(name, body string) {
	h.t.Helper()
	p := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *continuityHarness) status(host, code string) { h.write("status/"+host, code) }

// replicas sets the Traefik replicas of cell-0 and the routers each serves, enabled unless
// named in disabled.
func (h *continuityHarness) replicas(routers map[string][]string, disabled ...string) {
	h.t.Helper()
	var pods []string
	for pod, names := range routers {
		pods = append(pods, pod)
		var items []string
		for _, n := range names {
			status := "enabled"
			for _, d := range disabled {
				if d == pod+"/"+n {
					status = "disabled"
				}
			}
			items = append(items, `{"name":"`+n+`","status":"`+status+`"}`)
		}
		// A platform router, which is not judged.
		items = append(items, `{"name":"loop-runtime-edge-canary-edge-canary-1@kubernetescrd","status":"enabled"}`)
		h.write("routers/cell-0_"+pod+".json", "["+strings.Join(items, ",")+"]")
	}
	h.write("cell-0.pods", strings.Join(pods, " "))
}

func (h *continuityHarness) run(args ...string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra/staging/route-continuity.sh")}, args...)...)
	cmd.Env = append(append(os.Environ(), "PATH="+filepath.Join(h.dir, "bin")+":"+os.Getenv("PATH"), "FAKE_DIR="+h.dir), h.env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// asked returns the times each host was asked, in seconds since the epoch.
func (h *continuityHarness) asked() map[string][]float64 {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "asked"))
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
	times := map[string][]float64{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		host, at, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(at, 64)
		if err != nil {
			h.t.Fatal(err)
		}
		times[host] = append(times[host], f)
	}
	return times
}

func (h *continuityHarness) forget() {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.dir, "asked")); err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
}

const (
	shopRouter = "loop-runtime-tn-a-shop-production-shop-api-0a1b@kubernetescrd"
	blogRouter = "loop-runtime-tn-b-blog-production-blog-web-2c3d@kubernetescrd"
)

func (h *continuityHarness) allAnswer() {
	for _, host := range []string{"shop.apps.example.com", "api.shop.example.org", "blog.apps.example.com"} {
		h.status(host, "200")
	}
}

func TestRouteContinuityFailsWhenATenantHostStopsAnswering(t *testing.T) {
	h := newContinuityHarness(t)
	state := filepath.Join(h.dir, "state")
	h.status("shop.apps.example.com", "200")
	h.status("api.shop.example.org", "302")
	h.status("blog.apps.example.com", "401")
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	// After the sync, Traefik serves no route for the shop's platform host.
	h.status("shop.apps.example.com", "404")
	out, err := h.run("check", state)
	if err == nil {
		t.Fatalf("check passed with shop.apps.example.com answering 404 after the deploy:\n%s", out)
	}
	if !strings.Contains(out, "shop.apps.example.com answered 200 before the deploy and 404 after it") {
		t.Errorf("check does not name the host and both statuses:\n%s", out)
	}
	if strings.Contains(out, "blog.apps.example.com answered") || strings.Contains(out, "api.shop.example.org answered") {
		t.Errorf("check names hosts that still answer:\n%s", out)
	}
}

// No answer, a server error and a response cut after its headers all mean the app was not
// reached: curl's failure wins over the status it printed.
func TestRouteContinuityFailsOnNoAnswerAServerErrorOrACutResponse(t *testing.T) {
	for _, after := range []string{"", "502", "503", "cut 200"} {
		h := newContinuityHarness(t)
		state := filepath.Join(h.dir, "state")
		h.allAnswer()
		if out, err := h.run("record", state, "cell-0"); err != nil {
			t.Fatalf("record: %v\n%s", err, out)
		}
		want := "blog.apps.example.com answered 200 before the deploy and 000 after it"
		switch after {
		case "":
			if err := os.Remove(filepath.Join(h.dir, "status", "blog.apps.example.com")); err != nil {
				t.Fatal(err)
			}
		case "cut 200":
			h.status("blog.apps.example.com", after)
		default:
			h.status("blog.apps.example.com", after)
			want = "blog.apps.example.com answered 200 before the deploy and " + after + " after it"
		}
		out, err := h.run("check", state)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("after %q: check passed or did not say %q: %v\n%s", after, want, err, out)
		}
	}
}

// Traefik's rate limit answers 429 from inside the route: the route is served.
func TestRouteContinuityCountsARateLimitedAnswerAsServed(t *testing.T) {
	h := newContinuityHarness(t)
	state := filepath.Join(h.dir, "state")
	h.allAnswer()
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	h.status("shop.apps.example.com", "429")
	if out, err := h.run("check", state); err != nil {
		t.Fatalf("check failed on a 429, which Traefik answers only for a route it serves: %v\n%s", err, out)
	}
}

func TestRouteContinuityPassesWhenEveryAnsweringHostStillAnswers(t *testing.T) {
	h := newContinuityHarness(t)
	state := filepath.Join(h.dir, "state")
	h.status("shop.apps.example.com", "200")
	h.status("api.shop.example.org", "404")
	// blog.apps.example.com answers nothing before the deploy: it is not judged, and named.
	out, err := h.run("record", state, "cell-0")
	if err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	if !strings.Contains(out, "blog.apps.example.com answered 000 before the deploy: not judged") {
		t.Errorf("record does not name the host it could not judge:\n%s", out)
	}
	if out, err := h.run("check", state); err != nil {
		t.Fatalf("check failed with every answering host still answering: %v\n%s", err, out)
	}
	if _, asked := h.asked()["edge-canary.example.com"]; asked {
		t.Error("a platform route was asked; only tenant namespaces are judged")
	}
}

// An app at zero answers once the interceptor has woken it: record waits as long as KEDA does.
func TestRouteContinuityWaitsForAColdStartBeforeTheDeploy(t *testing.T) {
	h := newContinuityHarness(t)
	h.env = append(h.env, "ROUTE_CONTINUITY_BASELINE_TIMEOUT=5")
	state := filepath.Join(h.dir, "state")
	h.allAnswer()
	h.status("blog.apps.example.com", "slow 2 200")
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	h.status("blog.apps.example.com", "404")
	out, err := h.run("check", state)
	if err == nil || !strings.Contains(out, "blog.apps.example.com answered 200 before the deploy and 404 after it") {
		t.Fatalf("a host that answered after a cold start was not judged: %v\n%s", err, out)
	}
}

// The probe asks only what is not resolved yet, never one host more than once an interval (far
// below the cells' rate limit), and no request outlives the deadline.
func TestRouteContinuityRetriesOnlyWhatIsNotServedAndKeepsItsDeadline(t *testing.T) {
	h := newContinuityHarness(t)
	h.env = []string{"ROUTE_CONTINUITY_WAIT=4", "ROUTE_CONTINUITY_INTERVAL=1"}
	state := filepath.Join(h.dir, "state")
	h.allAnswer()
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	h.forget()
	h.status("blog.apps.example.com", "503")
	h.status("api.shop.example.org", "slow 30 200")
	start := time.Now()
	out, err := h.run("check", state)
	took := time.Since(start)
	if err == nil {
		t.Fatalf("check passed with blog answering 503 throughout:\n%s", out)
	}
	if took > 8*time.Second {
		t.Errorf("check took %s with a deadline of 4 s: a request ran past it\n%s", took, out)
	}
	asked := h.asked()
	if n := len(asked["shop.apps.example.com"]); n != 1 {
		t.Errorf("shop.apps.example.com, served from the first round, was asked %d times, want once", n)
	}
	blog := asked["blog.apps.example.com"]
	if len(blog) < 2 {
		t.Errorf("blog.apps.example.com was asked %d times within the deadline, want a retry", len(blog))
	}
	for i := 1; i < len(blog); i++ {
		if gap := blog[i] - blog[i-1]; gap < 0.9 {
			t.Errorf("blog.apps.example.com was asked twice %.2f s apart, more often than once an interval of 1 s", gap)
		}
	}
	if !strings.Contains(out, "api.shop.example.org answered 200 before the deploy and 000 after it") {
		t.Errorf("a host still not answering at the deadline is not named:\n%s", out)
	}
}

// One replica that stops serving a router fails the deploy, even when the public request reached
// the other one and answered.
func TestRouteContinuityFailsWhenAReplicaStopsServingARouter(t *testing.T) {
	h := newContinuityHarness(t)
	state := filepath.Join(h.dir, "state")
	h.allAnswer()
	h.replicas(map[string][]string{"traefik-a": {shopRouter, blogRouter}, "traefik-b": {shopRouter, blogRouter}})
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	h.replicas(map[string][]string{"traefik-a": {shopRouter, blogRouter}, "traefik-b": {shopRouter, blogRouter}}, "traefik-b/"+blogRouter)
	out, err := h.run("check", state)
	if err == nil || !strings.Contains(out, "cell-0/traefik-b does not serve router "+blogRouter) {
		t.Fatalf("check passed or did not name the replica and the router: %v\n%s", err, out)
	}
	if strings.Contains(out, "traefik-a does not serve") {
		t.Errorf("check names a replica that still serves every router:\n%s", out)
	}
}

// The sync replaces the replicas: every replica the cell runs after it must serve what any
// replica served before.
func TestRouteContinuityJudgesTheReplicasThatRunAfterTheDeploy(t *testing.T) {
	h := newContinuityHarness(t)
	state := filepath.Join(h.dir, "state")
	h.allAnswer()
	h.replicas(map[string][]string{"traefik-a": {shopRouter, blogRouter}, "traefik-b": {shopRouter, blogRouter}})
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	h.replicas(map[string][]string{"traefik-c": {shopRouter, blogRouter}, "traefik-d": {shopRouter}})
	out, err := h.run("check", state)
	if err == nil || !strings.Contains(out, "cell-0/traefik-d does not serve router "+blogRouter) {
		t.Fatalf("check passed or did not name the new replica that lacks a router: %v\n%s", err, out)
	}
	h.replicas(map[string][]string{"traefik-c": {shopRouter, blogRouter}, "traefik-d": {shopRouter, blogRouter}})
	if out, err := h.run("check", state); err != nil {
		t.Fatalf("check failed with every new replica serving every router: %v\n%s", err, out)
	}
}

// The first deploy after a rebuild finds no tenant route: the probe says so, in both steps,
// instead of passing without a word, so a deploy that judged nothing is not taken for a proof.
func TestRouteContinuitySaysWhenThereIsNoTenantRouteToJudge(t *testing.T) {
	h := newContinuityHarness(t)
	h.write("cell-0.json", `{"items":[{"metadata":{"namespace":"loop-runtime-edge-canary","name":"edge-canary"},"spec":{"routes":[{"match":"Host(`+"`edge-canary.example.com`"+`)"}]}}]}`)
	state := filepath.Join(h.dir, "state")
	for _, step := range [][]string{{"record", state, "cell-0"}, {"check", state}} {
		out, err := h.run(step...)
		if err != nil {
			t.Fatalf("%s with no tenant route: %v\n%s", step[0], err, out)
		}
		if !strings.Contains(out, "no tenant routes to judge") {
			t.Errorf("%s with no tenant route does not say there is nothing to judge:\n%s", step[0], out)
		}
	}
	// Tenant hosts that all answer 404 or nothing, with no tenant router, are not judged either.
	h = newContinuityHarness(t)
	state = filepath.Join(h.dir, "state")
	h.status("shop.apps.example.com", "404")
	for _, step := range [][]string{{"record", state, "cell-0"}, {"check", state}} {
		out, err := h.run(step...)
		if err != nil || !strings.Contains(out, "no tenant routes to judge") {
			t.Errorf("%s with no answering tenant host: %v\n%s", step[0], err, out)
		}
	}
}

// A preview twin lives only while the cell checks a candidate instance (#1967): it is gone
// once the stable route switches. The probe judges neither its router nor its host, or every
// promotion would read as a replica that stopped serving a route.
func TestRouteContinuityLeavesThePreviewTwinsOut(t *testing.T) {
	h := newContinuityHarness(t)
	h.write("cell-0.json", `{"items":[
	  {"metadata":{"namespace":"loop-runtime-tn-a-shop-production","name":"shop-api"},
	   "spec":{"entryPoints":["web","websecure"],"routes":[{"match":"Host(`+"`shop.apps.example.com`"+`)"},{"match":"Host(`+"`api.shop.example.org`"+`)"}]}},
	  {"metadata":{"namespace":"loop-runtime-tn-b-blog-production","name":"blog-web"},
	   "spec":{"routes":[{"match":"Host(`+"`blog.apps.example.com`"+`)"}]}},
	  {"metadata":{"namespace":"loop-runtime-tn-c-docs-production","name":"docs-web-p-0a1b2c3d"},
	   "spec":{"entryPoints":["preview"],"routes":[{"match":"Host(`+"`docs.apps.example.com`"+`) && Header(`+"`X-Loopscale-Instance`, `0a1b2c3d`"+`)"}]}}
	]}`)
	state := filepath.Join(h.dir, "state")
	h.allAnswer()
	h.status("docs.apps.example.com", "200")
	const twinRouter = "loop-runtime-tn-c-docs-production-docs-web-p-0a1b2c3d-9e8f@kubernetescrd"
	twin := func(pod string) string {
		return `{"name":"` + twinRouter + `","status":"enabled","entryPoints":["preview"]}`
	}
	h.replicas(map[string][]string{"traefik-a": {shopRouter, blogRouter}})
	h.write("routers/cell-0_traefik-a.json", `[{"name":"`+shopRouter+`","status":"enabled","entryPoints":["web","websecure"]},{"name":"`+blogRouter+`","status":"enabled"},`+twin("traefik-a")+`]`)
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	if asked := h.asked(); len(asked["docs.apps.example.com"]) > 0 {
		t.Errorf("record probed docs.apps.example.com, which only a preview twin routes")
	}
	h.forget()
	h.write("routers/cell-0_traefik-a.json", `[{"name":"`+shopRouter+`","status":"enabled","entryPoints":["web","websecure"]},{"name":"`+blogRouter+`","status":"enabled"}]`)
	if out, err := h.run("check", state); err != nil {
		t.Fatalf("check failed when a preview twin went away: %v\n%s", err, out)
	}
	if asked := h.asked(); len(asked["docs.apps.example.com"]) > 0 {
		t.Errorf("check probed docs.apps.example.com, which only a preview twin routes")
	}
	// A router on preview and a public entry point is no twin: it is judged.
	h.write("routers/cell-0_traefik-a.json", `[{"name":"`+shopRouter+`","status":"enabled","entryPoints":["preview","websecure"]},{"name":"`+blogRouter+`","status":"enabled"}]`)
	if out, err := h.run("record", state, "cell-0"); err != nil {
		t.Fatalf("record: %v\n%s", err, out)
	}
	h.write("routers/cell-0_traefik-a.json", `[{"name":"`+blogRouter+`","status":"enabled"}]`)
	if out, err := h.run("check", state); err == nil || !strings.Contains(out, "does not serve router "+shopRouter) {
		t.Fatalf("check passed although a router on preview and websecure went away: %v\n%s", err, out)
	}
}
