package controllers

import (
	"testing"

	"github.com/liqotech/liqo/pkg/consts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestIsNamespaceNameAllowed(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		allowed   []string
		excluded  []string
		want      bool
	}{
		{"Excluded pattern matches", "kube-system", []string{"tenant-*"}, []string{"kube-*"}, false},
		{"Exclusion wins over allowlist", "tenant-system", []string{"tenant-*"}, []string{"*-system"}, false},
		{"Allowed pattern matches", "tenant-a", []string{"tenant-*"}, []string{"kube-*"}, true},
		{"Allowed pattern mismatch", "default", []string{"tenant-*"}, []string{"kube-*"}, false},
		{"Empty allowlist permits non-excluded namespace", "default", nil, []string{"kube-*"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isNamespaceNameAllowed(tt.namespace, tt.allowed, tt.excluded); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsNamespaceLabelsAllowed(t *testing.T) {
	whitelist := map[string]string{"managed-by": "liqo"}
	blacklist := map[string]string{"ignore": "true", "frozen": ""}

	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{"Blacklisted key=value present", map[string]string{"managed-by": "liqo", "ignore": "true"}, false},
		{"Blacklisted key-only match present", map[string]string{"managed-by": "liqo", "frozen": "any"}, false},
		{"Whitelisted label missing", map[string]string{"other": "value"}, false},
		{"Whitelisted label mismatch", map[string]string{"managed-by": "helm"}, false},
		{"Valid labels", map[string]string{"managed-by": "liqo"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: tt.labels}}
			if got := isNamespaceLabelsAllowed(ns, whitelist, blacklist); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsLiqoRemoteNode(t *testing.T) {
	tests := []struct {
		name string
		node corev1.Node
		want bool
	}{
		{"Has remote label", corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{consts.RemoteClusterID: "cluster-a"}}}, true},
		{"Has virtual-node type label", corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{consts.TypeLabel: consts.TypeNode}}}, true},
		{"Has virtual prefix", corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "virtual-node-1"}}, true},
		{"Standard node", corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-0-1"}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isLiqoRemoteNode(tt.node); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
