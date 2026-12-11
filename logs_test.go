package managementinterface

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDownloadLogsBadPeriod(t *testing.T) {
	for _, q := range []string{"", "?hours=forever", "?hours=0", "?hours=-5", "?hours=999999"} {
		w := httptest.NewRecorder()
		DownloadLogs(w, httptest.NewRequest("GET", "/logs/download"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q: got status %d, want 400", q, w.Code)
		}
	}
}

func TestReverseLines(t *testing.T) {
	for in, want := range map[string]string{"": "", "a\n": "a\n", "a\nb\nc\n": "c\nb\na\n", "a\nb": "b\na\n"} {
		if got := string(reverseLines([]byte(in))); got != want {
			t.Errorf("reverseLines(%q) = %q, want %q", in, got, want)
		}
	}
}
