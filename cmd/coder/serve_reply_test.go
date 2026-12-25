package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReplyStreamRequiresAuthenticatedGetAndThread(t *testing.T) {
	mux := http.NewServeMux()
	serviceControl{}.installConsole(mux, "test-token")
	for _, tc := range []struct {
		method, query, auth string
		status              int
	}{
		{"GET", "?thread_id=t", "", 401},
		{"GET", "?thread_id=t", "Bearer invalid", 401},
		{"HEAD", "?thread_id=t", "Bearer test-token", 405},
		{"GET", "", "Bearer test-token", 400},
		{"GET", "?thread_id=t", "Bearer test-token", 404},
	} {
		req := httptest.NewRequest(tc.method, "/coder/v1/tasks/task/reply-stream"+tc.query, nil)
		req.Header.Set("Authorization", tc.auth)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != tc.status {
			t.Fatalf("%s %s: got %d, want %d", tc.method, tc.query, res.Code, tc.status)
		}
	}
}
