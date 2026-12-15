package main

import "testing"

func TestValidateJSONResponseStrictness(t *testing.T) {
	// Valid JSON with charset parameter -> OK
	out, err := validateJSONResponse(200, "application/json; charset=utf-8", []byte(`{"ok":true}`))
	if err != nil || out == "" {
		t.Fatalf("expected valid application/json to succeed, got out=%q err=%v", out, err)
	}

	// Rejects text/html, application/jsonp, empty Content-Type, and invalid JSON body under application/json
	badCases := []struct {
		ct   string
		body string
	}{
		{"text/html; charset=utf-8", `<html>hi</html>`},
		{"application/jsonp", `cb({})`},
		{"application/jsonp; charset=utf-8", `cb({"ok":true})`},
		{"application/json", `<html>not json</html>`},
		{"application/json", ``},
		{"", `{"ok":true}`},
	}
	for _, tc := range badCases {
		if _, err := validateJSONResponse(200, tc.ct, []byte(tc.body)); err == nil {
			t.Fatalf("expected validateJSONResponse to reject ct=%q body=%q", tc.ct, tc.body)
		}
	}
}
