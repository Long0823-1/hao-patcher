package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/plan/assemble"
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

// Automatic resume: LOCAL/work/build.json of a failed run that this configuration can continue is resumed;
// anything else starts again, and an unreadable record is an error.
func TestAutoPrior(t *testing.T) {
	local := t.TempDir()
	work := filepath.Join(local, "work")
	configJSON := func(name, container, esp string) string {
		return `{"work": "` + work + `", "size_bytes": 85899345920, "name": "` + name + `",
			"python": "/staged/python", "payload": "/staged/golden-payload", "kernel": "/staged/kernel",
			"kdk": "/staged/kdk", "fl": "/staged/fl", "esp": "/local/esp",
			"donor_tool": "/staged/tahoe-donors/make", "donors": {"native": "/local/native"},
			"container": "` + container + `", "confirm_container": "` + container + `",
			"esp_partition": "` + esp + `"}`
	}
	config, err := assemble.ParseConfig([]byte(configJSON("macOS", "disk5", "disk0s2")))
	if err != nil {
		t.Fatal(err)
	}
	// No record: a fresh start, no note.
	if prior, after, note, err := autoPrior(config); prior != nil || after || note != "" || err != nil {
		t.Fatalf("no record: prior %v note %q err %v", prior, note, err)
	}
	writeRecord := func(status, configuration string) {
		t.Helper()
		if err := os.MkdirAll(work, 0o755); err != nil {
			t.Fatal(err)
		}
		record := `{"status": "` + status + `", "configuration": ` + configuration + `, "steps": [
			{"name": "layout", "complete": true},
			{"name": "golden-system", "complete": true},
			{"name": "group-volumes"}]}`
		if err := os.WriteFile(filepath.Join(work, "build.json"), []byte(record), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Stopped in group-volumes, the container renumbered since: resumed there.
	writeRecord("failed", configJSON("macOS", "disk1", "disk9s2"))
	prior, after, note, err := autoPrior(config)
	if err != nil || prior == nil || after || note != "group-volumes" || prior.Work != work {
		t.Fatalf("resumable: prior %v note %q err %v", prior, note, err)
	}
	// A run that did not fail is not resumed.
	writeRecord("assembled", configJSON("macOS", "disk5", "disk0s2"))
	if prior, after, note, err := autoPrior(config); prior != nil || after || err != nil ||
		!strings.Contains(note, "did not fail") {
		t.Fatalf("assembled: prior %v note %q err %v", prior, note, err)
	}
	// Another kit's configuration is not resumed.
	writeRecord("failed", configJSON("Other", "disk5", "disk0s2"))
	if prior, after, note, err := autoPrior(config); prior != nil || after || err != nil ||
		!strings.Contains(note, "configuration differs") {
		t.Fatalf("another kit: prior %v note %q err %v", prior, note, err)
	}
	// Stopped in posts after a post completed, with the snapshot recorded (the 2026-12-30
	// container run: opencore-generic complete, hao-opencore stopped): resumed after the
	// snapshot, where the ESP-writing posts run again.
	writeSteps := func(configuration, snapshot, stopped string) {
		t.Helper()
		var steps []string
		for _, layer := range assemble.Layers {
			if layer.Name == stopped {
				steps = append(steps, `{"name": "`+layer.Name+`"}`)
				break
			}
			steps = append(steps, `{"name": "`+layer.Name+`", "complete": true}`)
		}
		steps = append(steps,
			`{"name": "post opencore-generic", "complete": true}`,
			`{"name": "post hao-opencore"}`)
		record := `{"status": "failed", "configuration": ` + configuration +
			`, "snapshot": ` + snapshot + `, "steps": [` + strings.Join(steps, ",") + `]}`
		if err := os.WriteFile(filepath.Join(work, "build.json"), []byte(record), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := `{"volume_uuid": "SYSTEM-UUID", "snapshots": [], "sealed": "No"}`
	writeSteps(configJSON("macOS", "disk1", "disk9s2"), snapshot, "posts")
	prior, after, note, err = autoPrior(config)
	if err != nil || prior == nil || !after || !strings.Contains(note, "posts (after the snapshot") ||
		!strings.Contains(note, "ESP-writing posts run again") {
		t.Fatalf("after the snapshot: prior %v after %v note %q err %v", prior, after, note, err)
	}
	// The same record without a recorded snapshot cannot be verified: not resumed.
	writeSteps(configJSON("macOS", "disk5", "disk0s2"), "null", "posts")
	if prior, after, note, err := autoPrior(config); prior != nil || after || err != nil ||
		!strings.Contains(note, "recorded no snapshot") {
		t.Fatalf("no snapshot recorded: prior %v after %v note %q err %v", prior, after, note, err)
	}
	// Another kit's configuration is not resumed after the snapshot either.
	writeSteps(configJSON("Other", "disk5", "disk0s2"), snapshot, "posts")
	if prior, after, note, err := autoPrior(config); prior != nil || after || err != nil ||
		!strings.Contains(note, "configuration differs") {
		t.Fatalf("another kit after the snapshot: prior %v after %v note %q err %v", prior, after, note, err)
	}
	// Stopped in efi-bundle with the snapshot recorded: resumed there, after the snapshot.
	writeSteps(configJSON("macOS", "disk5", "disk0s2"), snapshot, "efi-bundle")
	prior, after, note, err = autoPrior(config)
	if err != nil || prior == nil || !after || note != "efi-bundle (after the snapshot)" {
		t.Fatalf("efi-bundle: prior %v after %v note %q err %v", prior, after, note, err)
	}
	// An unreadable record is an error, never silently started over.
	if err := os.WriteFile(filepath.Join(work, "build.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := autoPrior(config); err == nil {
		t.Fatal("unreadable record accepted")
	}
}
