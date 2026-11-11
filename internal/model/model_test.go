package model

import "testing"

func TestValidID(t *testing.T) {
	for _, id := range []string{"20261110-215550-55d3", "20260101-000000-abcd"} {
		if !ValidID(id) {
			t.Errorf("%q refused", id)
		}
	}
	for _, id := range []string{"", "..", "../20261110-215550-55d3", "20261110-215550-55D3", "20261110-215550-55d", "20261110-215550-55d3x",
		"20261110/215550-55d3", "2026111a-215550-55d3", `20261110-215550-5\d3`, "20261110-215550-..d3"} {
		if ValidID(id) {
			t.Errorf("%q accepted", id)
		}
	}
}
