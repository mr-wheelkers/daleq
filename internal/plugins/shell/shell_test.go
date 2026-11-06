package shell

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPoolsFromConfig(t *testing.T) {
	specs, err := Plugin{}.Pools(json.RawMessage(`{"vms":{"slots":["v1","v2","v3"]},"phones":{"slots":["a"],"heal":"true"}}`))
	if err != nil || len(specs) != 2 || specs[0].Name != "phones" || specs[1].Size != 3 || strings.Join(specs[1].IDs, ",") != "v1,v2,v3" {
		t.Fatalf("%v %+v", err, specs)
	}
	if specs, err := (Plugin{}).Pools(nil); err != nil || len(specs) != 0 {
		t.Fatal(err, specs)
	}
	for _, bad := range []string{`{"Bad":{"slots":["a"]}}`, `{"x":{"slots":[]}}`, `{"x":{"slots":["a","a"]}}`, `{"x":{"slots":[""]}}`, `[1]`} {
		if _, err := (Plugin{}).Pools(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
