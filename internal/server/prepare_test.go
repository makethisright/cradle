package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
)

// prepareAs asks for the disks of box name as uid.
func prepareAs(s *Server, uid uint32, name string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/boxes/"+name+"/prepare", nil)
	handler(s).ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerUID{}, uid)))
	return w
}

func TestPrepareRefuses(t *testing.T) {
	s := testServer(t)
	if w := prepareAs(s, 1000, "a.default"); w.Code != http.StatusForbidden {
		t.Errorf("not root: %d %s", w.Code, w.Body)
	}
	if w := prepareAs(s, 0, "nope.default"); w.Code/100 != 4 {
		t.Errorf("no such box: %d %s", w.Code, w.Body)
	}
}

// Once the answer began, an error is its last line.
func TestPrepareError(t *testing.T) {
	s := startFakeBox(t, &killFakeRuntime{running: true})
	w := prepareAs(s, 0, "a.default")
	var last api.Prepare
	for dec := json.NewDecoder(w.Body); dec.More(); {
		last = api.Prepare{}
		if err := dec.Decode(&last); err != nil {
			t.Fatal(err)
		}
	}
	if w.Code != http.StatusOK || !strings.Contains(last.Error, "is running") {
		t.Errorf("%d, %+v", w.Code, last)
	}
}

// A daemon that stops cuts the answer off, which has the client ask again.
func TestPrepareClosing(t *testing.T) {
	s := testServer(t)
	s.Run.Close()
	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Errorf("recovered %v, want %v", got, http.ErrAbortHandler)
		}
	}()
	prepareAs(s, 0, "a.default")
}
