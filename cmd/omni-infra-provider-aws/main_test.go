package main

import (
	"slices"
	"testing"
	"time"
)

func TestEnvInt64OrDefault(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    int64
		wantErr bool
	}{
		{"unset", "", 20, false},
		{"valid", "50", 50, false},
		{"unit suffix", "50G", 0, true},
		{"trailing space", "50 ", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_INT64_ENV", tt.value)

			got, err := envInt64OrDefault("TEST_INT64_ENV", 20)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Expected error %v, got %v", tt.wantErr, err)
			}
			if got != tt.want {
				t.Errorf("Expected %d, got %d", tt.want, got)
			}
		})
	}
}

func TestEnvDurationOrDefault(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{"unset", "", 4 * time.Hour, false},
		{"valid", "90m", 90 * time.Minute, false},
		{"no unit", "3600", 0, true},
		{"garbage", "a day", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_DURATION_ENV", tt.value)

			got, err := envDurationOrDefault("TEST_DURATION_ENV", 4*time.Hour)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Expected error %v, got %v", tt.wantErr, err)
			}
			if got != tt.want {
				t.Errorf("Expected %s, got %s", tt.want, got)
			}
		})
	}
}

func TestEnvSetOrDefault(t *testing.T) {
	if got := envSetOrDefault("TEST_SET_ENV", "def"); got != "def" {
		t.Errorf("Expected def when unset, got %q", got)
	}

	t.Setenv("TEST_SET_ENV", "")
	if got := envSetOrDefault("TEST_SET_ENV", "def"); got != "" {
		t.Errorf("Expected empty when set empty, got %q", got)
	}

	t.Setenv("TEST_SET_ENV", "a,b")
	if got := envSetOrDefault("TEST_SET_ENV", "def"); got != "a,b" {
		t.Errorf("Expected a,b, got %q", got)
	}
}

func TestSplitList(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{"empty", "", nil},
		{"blank", " ", nil},
		{"single", "169.254.169.123", []string{"169.254.169.123"}},
		{"spaces trimmed", "a, b ,c", []string{"a", "b", "c"}},
		{"empty item kept", "a,,b", []string{"a", "", "b"}},
		{"trailing comma", "a,", []string{"a", ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitList(tt.value); !slices.Equal(got, tt.want) {
				t.Errorf("Expected %q, got %q", tt.want, got)
			}
		})
	}
}
