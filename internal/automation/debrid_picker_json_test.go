package automation

import (
	"encoding/json"
	"strings"
	"testing"
)

// A listing with nothing cached, or a plan that fills, swaps or leaves nothing, sends its
// lists as [] — the picker counts them, and null crashed the page.
func TestPickerListsNeverNull(t *testing.T) {
	b, err := json.Marshal(PickerList{Checked: 3})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"rows":[]`) || !strings.Contains(s, `"unchecked":[]`) || strings.Contains(s, "null") {
		t.Errorf("empty listing: %s", s)
	}
	b, err = json.Marshal(PickPlan{Usable: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"fill":[]`, `"swap":[]`, `"stay":[]`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("empty plan %s lacks %s", b, k)
		}
	}
	// A filled listing keeps its rows, and its other fields.
	b, _ = json.Marshal(PickerList{Rows: []PickerRow{{Token: "t", Usable: true}}, Checked: 1, ReadOnly: true})
	var back struct {
		Rows     []PickerRow `json:"rows"`
		Checked  int         `json:"checked"`
		ReadOnly bool        `json:"read_only"`
	}
	if err := json.Unmarshal(b, &back); err != nil || len(back.Rows) != 1 || back.Rows[0].Token != "t" || back.Checked != 1 || !back.ReadOnly {
		t.Errorf("round trip: %s %v", b, err)
	}
}
