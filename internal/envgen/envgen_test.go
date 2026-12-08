package envgen

import (
	"slices"
	"strings"
	"testing"
)

func TestEnvironDropsInheritedKeysVarsSet(t *testing.T) {
	t.Setenv("DB_PORT", "5432")
	env := Environ([]Var{{Key: "DB_PORT", Value: "20001"}})
	var got []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "DB_PORT=") {
			got = append(got, kv)
		}
	}
	if !slices.Equal(got, []string{"DB_PORT=20001"}) {
		t.Fatalf("DB_PORT entries = %v, want only holt's", got)
	}
}
