package controllers

import (
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
)

// isNamespaceNameAllowed evaluates globbing patterns on the namespace name
// BEFORE issuing any API server calls. If an exclusion pattern matches or if
// an inclusion pattern is defined and not matched, it returns false.
func isNamespaceNameAllowed(namespaceName string, allowed, excluded []string) bool {
	for _, pattern := range excluded {
		if matched, _ := filepath.Match(pattern, namespaceName); matched {
			return false
		}
	}
	if len(allowed) > 0 {
		for _, pattern := range allowed {
			if matched, _ := filepath.Match(pattern, namespaceName); matched {
				return true
			}
		}
		return false
	}
	return true
}

// isNamespaceLabelsAllowed applies label-based whitelist and blacklist policies.
// An empty policy value matches the presence of the label key regardless of value.
func isNamespaceLabelsAllowed(ns *corev1.Namespace, whitelist, blacklist map[string]string) bool {
	for k, v := range blacklist {
		if val, exists := ns.Labels[k]; exists && (v == "" || val == v) {
			return false
		}
	}
	for k, v := range whitelist {
		if val, exists := ns.Labels[k]; !exists || (v != "" && val != v) {
			return false
		}
	}
	return true
}
