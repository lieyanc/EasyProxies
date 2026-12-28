package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"
)

func TestEnvironmentErrorClassification(t *testing.T) {
	bindErr := fmt.Errorf("start box manager: %w", syscall.EADDRINUSE)
	if !isBindEnvironmentError(bindErr) {
		t.Fatal("expected EADDRINUSE to be classified as bind environment error")
	}
	strBindErr := errors.New("listen tcp 0.0.0.0:2323: bind: address already in use")
	if !isBindEnvironmentError(strBindErr) {
		t.Fatal("expected address already in use message to be classified as bind environment error")
	}
	appErr := errors.New("embedded monitor WebUI bundle is missing")
	if isBindEnvironmentError(appErr) {
		t.Fatal("non-bind application error must not be classified as bind environment error")
	}

	wrapped := EnvironmentError{Err: bindErr}
	if !IsEnvironmentError(wrapped) {
		t.Fatal("expected EnvironmentError to match IsEnvironmentError")
	}
	if IsEnvironmentError(appErr) {
		t.Fatal("plain error must not match IsEnvironmentError")
	}
}

func TestWaitForHTTPReady(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := waitForHTTPReady(ctx, srv.Listener.Addr()); err != nil {
		t.Fatalf("waitForHTTPReady failed on healthy server: %v", err)
	}
}
