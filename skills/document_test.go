package skills

import (
	"strings"
	"testing"
)

func TestParseSkillDocument(t *testing.T) {
	raw := "---\r\nname: check-latency\r\ndescription: >\r\n  Check latency\r\n  after a release.\r\nmetadata:\r\n  team: sre\r\n---\r\nInspect P95.\r\n"
	d, err := ParseDocument(raw)
	if err != nil || d.Name != "check-latency" || !strings.Contains(d.Description, "after a release") {
		t.Fatalf("%+v %v", d, err)
	}
	for _, invalid := range []string{"# Hello", strings.Replace(raw, "check-latency", "Bad Name", 1), strings.Replace(raw, "Inspect P95.", "", 1)} {
		if _, err := ParseDocument(invalid); err == nil {
			t.Fatal("accepted invalid skill")
		}
	}
}
