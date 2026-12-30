package opencore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCurrentConfigChoices(t *testing.T) {
	p := os.Getenv("HAO_TEST_FINAL_OC_CONFIG")
	if p == "" {
		t.Skip("finished build config not supplied")
	}
	dir := t.TempDir()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "config.plist")
	if err = os.WriteFile(f, b, 0644); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cfg, err := readCfg(r, "config.plist")
	if err != nil {
		t.Fatal(err)
	}
	set, err := elements(cfg)
	if err != nil {
		t.Fatal(err)
	}
	choices := slices.Sorted(maps.Keys(set))
	if len(choices) == 0 {
		t.Fatal("expected non-empty config choices")
	}
	t.Logf("%d config choices parsed", len(choices))
}

func TestPinnedKextAudit(t *testing.T) {
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const k = "Example.kext"
	const body = "a pinned driver"
	p := "EFI/OC/Kexts/" + k + "/Contents/MacOS/Example"
	if err = r.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := []byte(`<plist version="1.0"><dict><key>Kernel</key><dict><key>Add</key><array><dict><key>Enabled</key><true/><key>BundlePath</key><string>Example.kext</string></dict></array></dict></dict></plist>`)
	if err = r.WriteFile(Config, cfg, 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile("config-reasons.json", []byte(`{"kext:Example.kext":"fixture driver","nvram:WriteFlash=None":"default"}`), 0644); err != nil {
		t.Fatal(err)
	}
	m := map[string]provenance{k: {Kind: "oclp-generated", Files: map[string]string{"Contents/MacOS/Example": fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}}}
	b, _ := json.Marshal(m)
	if err = r.WriteFile("kext-provenance.json", b, 0644); err != nil {
		t.Fatal(err)
	}
	if err = Audit(context.Background(), r, r, nil); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile(p, []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = Audit(context.Background(), r, r, nil); err == nil || !strings.Contains(err.Error(), "Contents/MacOS/Example") {
		t.Fatalf("expected mismatch naming changed file, got %v", err)
	}
	// Restore original file, drop an AppleDouble sidecar inside the kext, verify Audit rejects it
	// and DropAppleDouble removes it cleanly so Audit passes again.
	if err = r.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	ad := path.Join(kextDir, k, "Contents/MacOS/._Example")
	if err = r.WriteFile(ad, []byte("appledouble"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = Audit(context.Background(), r, r, nil); err == nil || !strings.Contains(err.Error(), "Contents/MacOS/._Example") {
		t.Fatalf("expected AppleDouble file to fail Audit, got %v", err)
	}
	if err = DropAppleDouble(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if err = Audit(context.Background(), r, r, nil); err != nil {
		t.Fatalf("Audit failed after DropAppleDouble: %v", err)
	}
}

// On a shared ESP the Golden Gate configuration is derived from Tahoe's: an SSDT Tahoe already
// enables (SSDT-ALS0.aml) is inherited and needs no recorded reason, while one hao alone enabled
// still does.
func TestAuditInheritedChoices(t *testing.T) {
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cfgWith := func(ssdt string) []byte {
		return []byte(`<plist version="1.0"><dict><key>ACPI</key><dict><key>Add</key><array>` +
			`<dict><key>Enabled</key><true/><key>Path</key><string>` + ssdt + `</string></dict>` +
			`</array></dict></dict></plist>`)
	}
	if err = r.MkdirAll(filepath.Dir(Config), 0755); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile(Config, cfgWith("SSDT-ALS0.aml"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile("config-reasons.json", []byte(`{"nvram:WriteFlash=None":"default"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile("kext-provenance.json", []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	// Without the inherited configuration the ALS0 choice is unexplained.
	if err = Audit(context.Background(), r, r, nil); err == nil ||
		!strings.Contains(err.Error(), "no applicable recorded reason for acpi:SSDT-ALS0.aml") {
		t.Fatalf("unexplained ALS0: %v", err)
	}
	// Inherited from Tahoe's configuration: the person's own choice, no reason needed.
	if err = AuditWithInherited(context.Background(), r, r, nil, cfgWith("SSDT-ALS0.aml")); err != nil {
		t.Fatalf("inherited ALS0: %v", err)
	}
	// A different SSDT in Tahoe's configuration does not explain this one.
	if err = AuditWithInherited(context.Background(), r, r, nil, cfgWith("SSDT-EC.aml")); err == nil ||
		!strings.Contains(err.Error(), "acpi:SSDT-ALS0.aml") {
		t.Fatalf("unrelated inherited SSDT: %v", err)
	}
	// An unreadable inherited configuration is an error, not a silent exemption.
	if err = AuditWithInherited(context.Background(), r, r, nil, []byte("not a plist")); err == nil ||
		!strings.Contains(err.Error(), "inherited OpenCore configuration") {
		t.Fatalf("unreadable inherited: %v", err)
	}
}
