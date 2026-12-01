package agent

import (
	"reflect"
	"testing"

	"james/moneypenny/pkg/envelope"
)

func TestParseCopilotProjectSkills(t *testing.T) {
	raw := []byte(`[
		{"name":"push","description":"Release changes","source":"project","enabled":true,"path":"/private/push"},
		{"name":"disabled","source":"project","enabled":false},
		{"name":"personal","source":"personal","enabled":true},
		{"name":"../../not-a-command","source":"project","enabled":true}
	]`)
	got, err := parseCopilotProjectSkills(raw)
	want := []envelope.SkillInfo{{Name: "push", Description: "Release changes"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("catalog: got %+v, %v; want %+v", got, err, want)
	}
	if _, err := parseCopilotProjectSkills([]byte("null")); err == nil {
		t.Fatal("invalid catalog was indistinguishable from an empty list")
	}
}
