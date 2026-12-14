package main

import (
	"strings"
	"testing"
)

func TestValidateServicePublicationCommentBody(t *testing.T) {
	valid := "Reviewer note ✅\nwith markdown"
	if err := validateServicePublicationCommentBody(valid); err != nil {
		t.Fatalf("valid comment rejected: %v", err)
	}
	for name, body := range map[string]string{
		"empty":          " \n\t",
		"too many bytes": strings.Repeat("x", servicePublicationCommentMaxBytes+1),
		"control byte":   "safe text\x00",
		"delete byte":    "safe text\x7f",
	} {
		if err := validateServicePublicationCommentBody(body); err == nil {
			t.Errorf("%s comment accepted", name)
		}
	}
	if err := validateServicePublicationCommentBody(strings.Repeat("x", servicePublicationCommentMaxBytes)); err != nil {
		t.Fatalf("exact byte-boundary comment rejected: %v", err)
	}
}
