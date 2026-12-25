package admin

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The console reads .length of what it is sent. Three of its sections failed on a new installation
// because an empty list was sent as null.
func TestAnEmptyListIsSentAsAList(t *testing.T) {
	for want, v := range map[string]any{"[]": []string(nil), `["a"]`: []string{"a"}, "null": nil, `{"a":1}`: map[string]int{"a": 1}} {
		w := httptest.NewRecorder()
		send(w, v)
		if got := strings.TrimSpace(w.Body.String()); got != want {
			t.Errorf("%#v is sent as %s, want %s", v, got, want)
		}
	}
}
