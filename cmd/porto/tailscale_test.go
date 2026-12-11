package main

import "testing"

func TestParseTailscaleArgs(t *testing.T) {
	valid := []struct {
		action string
		args   []string
		want   tailscaleArgs
	}{
		{"expose", []string{"web"}, tailscaleArgs{Project: "web"}},
		{"expose", []string{"3000", "--https-port", "8443"}, tailscaleArgs{Port: 3000, HTTPSPort: 8443}},
		{"expose", []string{"--funnel", "web"}, tailscaleArgs{Project: "web", Funnel: true}},
		{"unexpose", []string{"web"}, tailscaleArgs{Project: "web"}},
		{"unexpose", []string{"--https-port=443"}, tailscaleArgs{HTTPSPort: 443}},
	}
	for _, test := range valid {
		got, err := parseTailscaleArgs(test.action, test.args)
		if err != nil || got != test.want {
			t.Fatalf("%s %q = %+v, %v; want %+v", test.action, test.args, got, err, test.want)
		}
	}
	invalid := []struct {
		action string
		args   []string
	}{
		{"expose", nil},
		{"expose", []string{"a", "b"}},
		{"expose", []string{"--https-port", "443"}},
		{"unexpose", nil},
		{"unexpose", []string{"web", "--https-port", "443"}},
		{"unexpose", []string{"--funnel", "web"}},
	}
	for _, test := range invalid {
		if _, err := parseTailscaleArgs(test.action, test.args); err == nil {
			t.Fatalf("%s %q should fail", test.action, test.args)
		}
	}
}
