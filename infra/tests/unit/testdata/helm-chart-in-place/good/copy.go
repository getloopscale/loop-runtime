package fixture

import (
	"os/exec"
	"path/filepath"
)

func ChartsDir() string { return "charts" }

func copyChart(name string) string {
	dir := "/tmp/copy/" + name
	exec.Command("helm", "dependency", "build", dir).Run()
	return dir
}

func install() {
	values := filepath.Join(ChartsDir(), "loop-runtime-crds", "values-cell.yaml")
	chart := copyChart("loop-runtime-crds")
	exec.Command("helm", "install", "crds", chart, "--values", values).Run()
	exec.Command("helm", "template", "crds", filepath.Join(ChartsDir(), "loop-runtime-crds")).Run()
}
