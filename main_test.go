package main

import (
	"reflect"
	"testing"

	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
)

func TestParseCSV(t *testing.T) {
	tests := []struct {
		input    string
		expected []string
	}{
		{"", nil},
		{"a,b,c", []string{"a", "b", "c"}},
		{" tenant-*, kube-system ,", []string{"tenant-*", "kube-system"}},
		// Malformed input
		{",,,", nil},
		{"   ", nil},
		{"a,,b", []string{"a", "b"}},
	}

	for _, tt := range tests {
		result := parseCSV(tt.input)
		if !reflect.DeepEqual(result, tt.expected) {
			t.Errorf("parseCSV(%q) = %v; want %v", tt.input, result, tt.expected)
		}
	}
}

func TestParseLabels(t *testing.T) {
	tests := []struct {
		input    string
		expected map[string]string
	}{
		{"", map[string]string{}},
		{"env=prod,tier=backend", map[string]string{"env": "prod", "tier": "backend"}},
		{"requires-offloading, tier=frontend , ", map[string]string{"requires-offloading": "", "tier": "frontend"}},
		// Malformed input
		{"=prod", map[string]string{}},
		{" = ,=", map[string]string{}},
		{",,,", map[string]string{}},
		{"env = prod", map[string]string{"env": "prod"}},
		{"env=", map[string]string{"env": ""}},
		{"env==prod", map[string]string{"env": "=prod"}},
		{"env=a,env=b", map[string]string{"env": "b"}},
	}

	for _, tt := range tests {
		result := parseLabels(tt.input)
		if !reflect.DeepEqual(result, tt.expected) {
			t.Errorf("parseLabels(%q) = %v; want %v", tt.input, result, tt.expected)
		}
	}
}

func TestParseNamespaceMappingStrategy(t *testing.T) {
	tests := []struct {
		input   string
		want    offloadingv1beta1.NamespaceMappingStrategyType
		wantErr bool
	}{
		{"DefaultName", offloadingv1beta1.DefaultNameMappingStrategyType, false},
		{" EnforceSameName ", offloadingv1beta1.EnforceSameNameMappingStrategyType, false},
		{"SelectedName", "", true},
		{"", "", true},
		{"invalid", "", true},
	}

	for _, tt := range tests {
		got, err := parseNamespaceMappingStrategy(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseNamespaceMappingStrategy(%q) err = %v; wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("parseNamespaceMappingStrategy(%q) = %q; want %q", tt.input, got, tt.want)
		}
	}
}

func TestParsePodOffloadingStrategy(t *testing.T) {
	tests := []struct {
		input   string
		want    offloadingv1beta1.PodOffloadingStrategyType
		wantErr bool
	}{
		{"LocalAndRemote", offloadingv1beta1.LocalAndRemotePodOffloadingStrategyType, false},
		{" Remote ", offloadingv1beta1.RemotePodOffloadingStrategyType, false},
		{"Local", "", true},
		{"", "", true},
		{"invalid", "", true},
	}

	for _, tt := range tests {
		got, err := parsePodOffloadingStrategy(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("parsePodOffloadingStrategy(%q) err = %v; wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("parsePodOffloadingStrategy(%q) = %q; want %q", tt.input, got, tt.want)
		}
	}
}
