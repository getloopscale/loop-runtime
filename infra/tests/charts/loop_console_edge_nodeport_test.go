package charts

import (
	"strings"
	"testing"
)

// TestLoopConsoleNodePortIsOptional keeps the chart usable where the edge does not apply.
//
// A hardcoded NodePort would force every consumer of this chart into a topology that
// only dev-public needs. The template must stay ClusterIP-capable, and emit the
// nodePort line only when one is configured.
func TestLoopConsoleNodePortIsOptional(t *testing.T) {
	out := renderChart(t, publishedChart(t, "loop-console"), "loop-console",
		map[string]string{"service.type": "ClusterIP", "service.nodePort": "null"})
	svc := extractServiceBlock(out, "loop-console")
	if strings.Contains(svc, "nodePort:") {
		t.Errorf("a ClusterIP render must not emit nodePort; got:\n%s", svc)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
