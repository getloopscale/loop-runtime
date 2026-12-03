package unit

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// loopdatabases is built by getloopscale/loop-databases. Its pin moved in git from
// develop-a1798f3 to develop-eb8ca92, and staging kept running develop-a1798f3: deploy.sh
// only follows git for the images it lists as built elsewhere, and loopdatabases was not
// listed, so the previous deploy's tag won.
func TestStagingDeployFollowsTheGitPinOfLoopdatabases(t *testing.T) {
	h := newDeployHarness(t)
	h.commit(stagingPins + "    loopdatabases: \"develop-aaaaaaa\"\n")
	h.artifactsRun("completed", "success")
	if out, err := h.deploy(); err != nil {
		t.Fatalf("first deploy failed: %v\n%s", err, out)
	}
	h.commit(stagingPins + "    loopdatabases: \"develop-bbbbbbb\"\n")

	if out, err := h.deploy(); err != nil {
		t.Fatalf("second deploy failed: %v\n%s", err, out)
	}

	calls := h.deployedTags()
	if len(calls) != 2 {
		t.Fatalf("the platform ran %d times, want 2", len(calls))
	}
	if got := calls[1]["loopdatabases"]; got != "develop-bbbbbbb" {
		t.Errorf("loopdatabases deployed as %q after its pin moved to develop-bbbbbbb", got)
	}
}

// Every image staging pins is either built by this repository's artifacts workflow, and
// then deploy.sh finds its newest build, or built by another repository, and then deploy.sh
// must follow the pin in git. An image in neither list never moves after the first deploy.
func TestStagingDeployListsEveryPinnedImageThisRepositoryDoesNotBuild(t *testing.T) {
	var env struct {
		PlatformImages struct {
			Tags map[string]string `yaml:"tags"`
		} `yaml:"platformImages"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", "staging.yaml")), &env); err != nil {
		t.Fatalf("parse staging.yaml: %v", err)
	}
	if len(env.PlatformImages.Tags) == 0 {
		t.Fatal("staging.yaml pins no image under platformImages.tags")
	}

	workflow := readRepoFile(t, ".github", "workflows", "release-artifacts.yml")
	all := regexp.MustCompile(`(?m)^\s*ALL='(\[.*\])'\s*$`).FindStringSubmatch(workflow)
	if all == nil {
		t.Fatal("release-artifacts.yml has no ALL='[...]' image matrix")
	}
	var matrix []struct {
		Image string `json:"image"`
	}
	if err := json.Unmarshal([]byte(all[1]), &matrix); err != nil {
		t.Fatalf("parse the ALL matrix: %v", err)
	}
	built := map[string]bool{}
	for _, m := range matrix {
		built[m.Image] = true
	}

	script := readRepoFile(t, "infra", "staging", "deploy.sh")
	list := regexp.MustCompile(`(?m)^EXTERNAL_IMAGES="([^"]*)"`).FindStringSubmatch(script)
	if list == nil {
		t.Fatal("deploy.sh has no EXTERNAL_IMAGES=\"...\" line")
	}
	external := map[string]bool{}
	for _, image := range strings.Fields(list[1]) {
		external[image] = true
	}

	var missing []string
	for image := range env.PlatformImages.Tags {
		if !built[image] && !external[image] {
			missing = append(missing, image)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("staging pins %v, which release-artifacts.yml does not build and EXTERNAL_IMAGES does not list: their pins in git never reach staging", missing)
	}
}
