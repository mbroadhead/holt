package envgen

import (
	"os/exec"
	"testing"
)

func TestQuoteSurvivesEval(t *testing.T) {
	for _, v := range []string{"plain", "postgres://h:1/app?sslmode=disable&connect_timeout=5", "a;touch /tmp/x", "it's", "$HOME", "a|b", "*", "(x)", ""} {
		out, err := exec.Command("sh", "-c", "export V="+quote(v)+"; printf %s \"$V\"").Output()
		if err != nil || string(out) != v {
			t.Errorf("%q came back %q (%v)", v, out, err)
		}
	}
}

func TestDotenvKeepsURLsBare(t *testing.T) {
	url := "postgres://u@h:5432/db?sslmode=disable&x=1"
	if out, _ := Format([]Var{{Key: "DATABASE_URL", Value: url}}, "dotenv"); out != "DATABASE_URL="+url+"\n" {
		t.Fatalf("%q", out)
	}
}
