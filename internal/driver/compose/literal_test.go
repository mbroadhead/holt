package compose

import "testing"

func TestLiteralEscapesDollar(t *testing.T) {
	if got := literal(map[string]string{"P": "abc$def$$"})["P"]; got != "abc$$def$$$$" {
		t.Fatal(got)
	}
}
