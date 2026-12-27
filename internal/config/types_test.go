package config

import "testing"

func TestTCPRouteConfig_TargetName(t *testing.T) {
	tests := []struct {
		name     string
		route    TCPRouteConfig
		expected string
	}{
		{
			name:     "returns service name",
			route:    TCPRouteConfig{Service: "postgres"},
			expected: "postgres",
		},
		{
			name:     "returns pod name when no service",
			route:    TCPRouteConfig{Pod: "my-pod"},
			expected: "my-pod",
		},
		{
			name:     "prefers service over pod",
			route:    TCPRouteConfig{Service: "svc", Pod: "pod"},
			expected: "svc",
		},
		{
			name:     "returns empty when neither set",
			route:    TCPRouteConfig{},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.route.TargetName()
			if result != tt.expected {
				t.Errorf("TargetName() = %q, want %q", result, tt.expected)
			}
		})
	}
}
