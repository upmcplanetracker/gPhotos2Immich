package main

import (
	"context"
	"testing"
	"time"
)

func TestWebPort(t *testing.T) {
	for value, want := range map[string]int{"": 8080, " 9000 ": 9000, "65535": 65535, "0": 0, "abc": 0, "70000": 0, "80 80": 0} {
		t.Setenv("PORT", value)
		got, err := webPort()
		if got != want || (err == nil) != (want != 0) {
			t.Errorf("PORT=%q: got %d, %v", value, got, err)
		}
	}
}

func TestCheckTimeZone(t *testing.T) {
	for value, ok := range map[string]bool{"": true, "UTC": true, "America/New_York": true, "America/New_Yrok": false} {
		t.Setenv("TZ", value)
		if err := checkTimeZone(); (err == nil) != ok {
			t.Errorf("TZ=%q: %v", value, err)
		}
	}
}

// A failed start must be retried without anyone editing the configuration.
func TestWaitForRetry(t *testing.T) {
	if !waitForRetry(context.Background(), make(chan struct{}), 10*time.Millisecond) {
		t.Fatal("the delay must end the wait")
	}
	reload := make(chan struct{}, 1)
	reload <- struct{}{}
	if !waitForRetry(context.Background(), reload, time.Hour) {
		t.Fatal("a configuration change must end the wait")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitForRetry(ctx, make(chan struct{}), time.Hour) {
		t.Fatal("shutdown must not start the app again")
	}
}
