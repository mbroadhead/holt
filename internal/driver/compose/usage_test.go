package compose

import "testing"

func TestSize(t *testing.T) {
	for in, want := range map[string]int64{
		"0B": 0, "335.6kB": 335600, "13.9MB": 13900000, "1.659MB (29%)": 1659000,
		"11.37MiB": 11922309, "2GiB": 2 << 30, "": 0, "N/A": 0,
	} {
		if got := Size(in); got != want {
			t.Errorf("Size(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestLabels(t *testing.T) {
	l := Labels("dev.holt.instance=shop,dev.holt.service=postgres,empty=")
	if l["dev.holt.instance"] != "shop" || l["dev.holt.service"] != "postgres" || len(l) != 3 {
		t.Fatal(l)
	}
}
