package store

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewClickHouse(t *testing.T) {
	for _, tt := range []struct{ url, db, user, password string }{
		{"http://localhost:8123", "pgsm", "", ""},
		{"https://w:p%40ss@ch.example.com:8443/history", "history", "w", "p@ss"},
	} {
		c, err := NewClickHouse(tt.url)
		if err != nil {
			t.Fatal(err)
		}
		if c.db != tt.db || c.user != tt.user || c.password != tt.password || strings.Contains(c.base.String(), "@") {
			t.Errorf("%s: %+v", tt.url, c)
		}
	}
	for _, u := range []string{"localhost:8123", "clickhouse://h:9000", "http://", "http://h/a;b", "http://h/db?user=x", "http://u:s3cr%zzet@h"} {
		_, err := NewClickHouse(u)
		if err == nil {
			t.Errorf("%s: no error", u)
		} else if strings.Contains(err.Error(), "s3cr") {
			t.Errorf("the error shows the password: %v", err)
		}
	}
}

func TestClickHouseErrors(t *testing.T) {
	var code, body string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if code != "" {
			w.Header().Set("X-ClickHouse-Exception-Code", code)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	url := strings.Replace(srv.URL, "http://", "http://writer:s3cret@", 1)
	c, err := NewClickHouse(url)
	if err != nil {
		t.Fatal(err)
	}
	write := func() error {
		_, err := c.Write(context.Background(), Batch{Target: "orders", Stats: stats(1, 1)})
		return err
	}
	for _, tt := range []struct {
		name, code, body string
		status           int
		permanent        bool
	}{
		{"bad data", "27", "Code: 27. DB::Exception: Cannot parse input", 400, true},
		{"too many parts", "252", "Code: 252. DB::Exception: Too many parts", 500, false},
		{"a proxy", "", "", 502, false},
		{"an error after the status", "", "Code: 241. DB::Exception: Memory limit exceeded", 200, false},
	} {
		code, body, status = tt.code, tt.body, tt.status
		err := write()
		var p PermanentError
		if err == nil || errors.As(err, &p) != tt.permanent {
			t.Errorf("%s: %v, permanent should be %v", tt.name, err, tt.permanent)
		}
		if c.written["orders"] {
			t.Errorf("%s: the next write would not look for repeated rows", tt.name)
		}
	}
	srv.Close()
	if err := write(); err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "INSERT") {
		t.Errorf("want a short error without the password or the statement, got %v", err)
	}
}
