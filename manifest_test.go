package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The host holds what the module does as itself to permissions: alone; an
// entry under checks: only lets it ask about a person. The automatic printer
// run reads jobs (observe), lists files and deletes (operate) as the module,
// and every fake in the tests would let it.
func TestManifestRequestsWhatTheAutomaticRunDoes(t *testing.T) {
	raw, err := os.ReadFile("module.yaml")
	if err != nil {
		t.Fatal(err)
	}

	list := func(key string) string {
		found := regexp.MustCompile(`(?m)^` + key + `:\n((?:  - .*\n)+)`).FindSubmatch(raw)
		if found == nil {
			t.Fatalf("module.yaml has no list %s", key)
		}

		return string(found[1])
	}

	for _, action := range []string{"read_storage", "observe", "operate"} {
		if !strings.Contains(list("permissions"), "  - "+action+"\n") {
			t.Errorf("permissions lacks %s", action)
		}

		if strings.Contains(list("checks"), "  - "+action+"\n") {
			t.Errorf("%s is under permissions and checks, which the host refuses", action)
		}
	}
}
