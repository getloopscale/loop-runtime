package fixture

import (
	"os/exec"
	"path/filepath"
)

func ChartsDir() string { return "charts" }

func run(args ...string) {}

func build(root string) {
	exec.Command("helm", "dependency", "build", filepath.Join(root, "charts", "loop-runtime-crds")).Run()
	run("helm", "dependency", "build", "charts/loop-runtime-api")
}

func install(root string) {
	chart := filepath.Join(root, "charts/loop-runtime-api")
	values := filepath.Join(ChartsDir(), "loop-runtime-api", "values.yaml")
	run("helm", "upgrade", "--install", "api", chart, "-f", values)
	exec.Command("helm", append([]string{"install", "crds", filepath.Join(ChartsDir(), "loop-runtime-crds")}, "--wait")...).Run()
	helm("install", "crds", ChartsDir()+"/loop-runtime-crds")
}

func helm(args ...string) {}
