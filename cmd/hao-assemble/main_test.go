package main

import (
	"io"
	"strings"
	"testing"
)

func TestParseOptionsImageUnchanged(t *testing.T) {
	o, err := parseOptions([]string{"-volgroup", "prog", "-finish", "firmlinks,snapshot", "KIT", "LOCAL"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if o.container != "" || o.esp != "" || o.kit != "KIT" || o.local != "LOCAL" || o.finish != "firmlinks,snapshot" {
		t.Fatalf("image options changed: %+v", o)
	}
}

func TestParseOptionsContainer(t *testing.T) {
	for _, args := range [][]string{
		{"-container", "disk5", "-confirm-container", "disk5", "-esp", "disk0s1", "KIT", "LOCAL"},
		{"--container", "/dev/disk5", "--confirm-container", "disk5", "--esp", "/dev/disk0s1", "KIT", "LOCAL"},
	} {
		o, err := parseOptions(args, io.Discard)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if o.container != "disk5" || o.esp != "disk0s1" {
			t.Fatalf("%v: %+v", args, o)
		}
	}
}

func TestParseOptionsContainerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		why  string
	}{
		{"unconfirmed", []string{"-container", "disk5", "-esp", "disk0s1", "KIT", "LOCAL"}, "not confirmed"},
		{"another name typed", []string{"-container", "disk5", "-confirm-container", "disk6", "-esp", "disk0s1", "KIT", "LOCAL"}, "not confirmed"},
		{"no ESP", []string{"-container", "disk5", "-confirm-container", "disk5", "KIT", "LOCAL"}, "ESP"},
		{"ESP not a partition", []string{"-container", "disk5", "-confirm-container", "disk5", "-esp", "disk0", "KIT", "LOCAL"}, "diskNsM"},
		{"container not whole", []string{"-container", "disk0s4", "-confirm-container", "disk0s4", "-esp", "disk0s1", "KIT", "LOCAL"}, "diskN"},
		{"confirmation without container", []string{"-confirm-container", "disk5", "KIT", "LOCAL"}, "needs a container"},
		{"ESP without container", []string{"-esp", "disk0s1", "KIT", "LOCAL"}, "needs a container"},
		{"finish with container", []string{"-container", "disk5", "-confirm-container", "disk5", "-esp", "disk0s1", "-finish", "snapshot", "KIT", "LOCAL"}, "image file"},
		{"missing LOCAL", []string{"-container", "disk5", "-confirm-container", "disk5", "-esp", "disk0s1", "KIT"}, "KIT LOCAL"},
	} {
		if _, err := parseOptions(tc.args, io.Discard); err == nil || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.why)
		}
	}
}
