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

// Every category elements keys follows the same rule: a choice the running system's
// configuration already has is inherited and needs no recorded reason, a choice added on top
// needs one (or the embedded copy of hao's own recorded reasons), and an unexplained one stops
// the audit naming its key. One representative per category, so a new category or a missing
// reason fails here instead of one assembly at a time.
func TestAuditCategoriesInheritedOrReasoned(t *testing.T) {
	const apple = "7C436110-AB2A-4BBB-A880-FE41995C9F82"
	cases := []struct {
		name, inner, key string
		embedded         bool // hao's embedded recorded reasons already cover this key
	}{
		{"acpi", `<key>ACPI</key><dict><key>Add</key><array><dict><key>Enabled</key><true/><key>Path</key><string>SSDT-EXAMPLE.aml</string></dict></array></dict>`, "acpi:SSDT-EXAMPLE.aml", false},
		{"kext", `<key>Kernel</key><dict><key>Add</key><array><dict><key>Enabled</key><true/><key>BundlePath</key><string>Example.kext</string></dict></array></dict>`, "kext:Example.kext", false},
		{"kernel-patch", `<key>Kernel</key><dict><key>Patch</key><array><dict><key>Enabled</key><true/><key>Comment</key><string>Example patch</string></dict></array></dict>`, "kernel-patch:Example patch", false},
		{"kernel-block", `<key>Kernel</key><dict><key>Block</key><array><dict><key>Enabled</key><true/><key>Identifier</key><string>com.example.Blocked</string></dict></array></dict>`, "kernel-block:com.example.Blocked", false},
		{"device", `<key>DeviceProperties</key><dict><key>Add</key><dict><key>PciRoot(0x0)/Pci(0x1f,0x3)</key><dict/></dict></dict></dict>`, "device:PciRoot(0x0)/Pci(0x1f,0x3)", false},
		{"device-igpu-caller", `<key>DeviceProperties</key><dict><key>Add</key><dict><key>PciRoot(0x0)/Pci(0x2,0x0)</key><dict/></dict></dict></dict>`, "device:PciRoot(0x0)/Pci(0x2,0x0)", true},
		{"kernel-quirk", `<key>Kernel</key><dict><key>Quirks</key><dict><key>ExampleQuirk</key><true/></dict></dict>`, "kernel-quirk:ExampleQuirk", false},
		{"kernel-quirk-dummy-caller", `<key>Kernel</key><dict><key>Quirks</key><dict><key>DummyPowerManagement</key><true/></dict></dict>`, "kernel-quirk:DummyPowerManagement", true},
		{"kernel-quirk-int", `<key>Kernel</key><dict><key>Quirks</key><dict><key>ResizeAppleGpuBars</key><integer>1</integer></dict></dict>`, "kernel-quirk:ResizeAppleGpuBars=1", false},
		{"booter-quirk", `<key>Booter</key><dict><key>Quirks</key><dict><key>ExampleQuirk</key><true/></dict></dict>`, "booter-quirk:ExampleQuirk", false},
		{"uefi-quirk", `<key>UEFI</key><dict><key>Quirks</key><dict><key>ExampleQuirk</key><true/></dict></dict>`, "uefi-quirk:ExampleQuirk", false},
		{"kernel-emulate-dummy", `<key>Kernel</key><dict><key>Emulate</key><dict><key>DummyPowerManagement</key><true/></dict></dict>`, "kernel-emulate:DummyPowerManagement", true},
		{"kernel-emulate-cpuid", `<key>Kernel</key><dict><key>Emulate</key><dict><key>Cpuid1Data</key><data>QUJD</data></dict></dict>`, "kernel-emulate:Cpuid1Data=414243", false},
		{"security", `<key>Misc</key><dict><key>Security</key><dict><key>Vault</key><string>Secure</string></dict></dict>`, "security:Vault=Secure", false},
		{"security-allowsetdefault-false", `<key>Misc</key><dict><key>Security</key><dict><key>AllowSetDefault</key><false/></dict></dict>`, "security:AllowSetDefault=False", true},
		{"security-scanpolicy-apfs-only", `<key>Misc</key><dict><key>Security</key><dict><key>ScanPolicy</key><integer>17760515</integer></dict></dict>`, "security:ScanPolicy=17760515", true},
		{"security-scanpolicy-apfs-only-usb", `<key>Misc</key><dict><key>Security</key><dict><key>ScanPolicy</key><integer>19857667</integer></dict></dict>`, "security:ScanPolicy=19857667", true},
		{"security-scanpolicy-hfs", `<key>Misc</key><dict><key>Security</key><dict><key>ScanPolicy</key><integer>17761027</integer></dict></dict>`, "security:ScanPolicy=17761027", false},
		{"nvram-add", `<key>NVRAM</key><dict><key>Add</key><dict><key>` + apple + `</key><dict><key>example-var</key><string>x</string></dict></dict></dict></dict>`, "nvram-add:" + apple + ":example-var", false},
		{"nvram-add-csr", `<key>NVRAM</key><dict><key>Add</key><dict><key>` + apple + `</key><dict><key>csr-active-config</key><data>/w8AAA==</data></dict></dict></dict></dict>`, "nvram-add:" + apple + ":csr-active-config=ff0f0000", false},
		{"nvram-delete", `<key>NVRAM</key><dict><key>Delete</key><dict><key>` + apple + `</key><array><string>example-var</string></array></dict></dict></dict>`, "nvram-delete:" + apple + ":example-var", false},
		{"writeflash-absent", ``, "nvram:WriteFlash=None", true},
		{"writeflash-false", `<key>NVRAM</key><dict><key>WriteFlash</key><false/></dict>`, "nvram:WriteFlash=False", true},
		{"writeflash-other", `<key>NVRAM</key><dict><key>WriteFlash</key><string>yes</string></dict>`, "nvram:WriteFlash=yes", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := []byte(`<plist version="1.0"><dict>` + tc.inner + `</dict></plist>`)
			run := func(reasons map[string]string, inherited []byte) error {
				dir := t.TempDir()
				r, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				if err = r.MkdirAll(path.Dir(Config), 0755); err != nil {
					t.Fatal(err)
				}
				if err = r.WriteFile(Config, cfg, 0644); err != nil {
					t.Fatal(err)
				}
				b, _ := json.Marshal(reasons)
				if err = r.WriteFile("config-reasons.json", b, 0644); err != nil {
					t.Fatal(err)
				}
				if err = r.WriteFile("kext-provenance.json", []byte(`{"Example.kext":{"kind":"hao"}}`), 0644); err != nil {
					t.Fatal(err)
				}
				return AuditWithInherited(context.Background(), r, r, nil, inherited)
			}
			// Inherited from the running system's configuration: no reason needed.
			if err := run(map[string]string{}, cfg); err != nil {
				t.Fatalf("inherited %s: %v", tc.key, err)
			}
			// Added on top with no recorded reason: stops, naming the key, unless hao's
			// embedded recorded reasons cover it (a kit staged before the reason was
			// recorded still assembles).
			err := run(map[string]string{}, nil)
			if tc.embedded {
				if err != nil {
					t.Fatalf("embedded reason for %s: %v", tc.key, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "no applicable recorded reason for "+tc.key) {
				t.Fatalf("unexplained %s: %v", tc.key, err)
			}
			// Added on top with a recorded reason: passes (the kext's provenance pin is
			// the fixture's hao pin above).
			if err := run(map[string]string{tc.key: "fixture reason"}, nil); err != nil {
				t.Fatalf("reasoned %s: %v", tc.key, err)
			}
		})
	}
}

// A reason recorded as generic-image-only applies only to a generic image: the quirks
// opencore-generic copies from the QEMU reference need the generic target and its
// UpdateSMBIOSMode, and stop the audit without them.
func TestAuditGenericOnlyReason(t *testing.T) {
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cfg := func(mode string) []byte {
		return []byte(`<plist version="1.0"><dict><key>Kernel</key><dict><key>Quirks</key><dict>` +
			`<key>AppleCpuPmCfgLock</key><true/></dict></dict>` +
			`<key>PlatformInfo</key><dict><key>UpdateSMBIOSMode</key><string>` + mode + `</string></dict></dict></plist>`)
	}
	if err = r.MkdirAll(path.Dir(Config), 0755); err != nil {
		t.Fatal(err)
	}
	// The recipe's files are a stale kit's: no reasons of its own.
	if err = r.WriteFile("config-reasons.json", []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile("kext-provenance.json", []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	generic := []byte(`{"opencore_generic":true}`)
	if err = r.WriteFile(Config, cfg("Create"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = AuditWithInherited(context.Background(), r, r, generic, nil); err != nil {
		t.Fatalf("generic image: %v", err)
	}
	if err = AuditWithInherited(context.Background(), r, r, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "kernel-quirk:AppleCpuPmCfgLock") {
		t.Fatalf("non-generic target: %v", err)
	}
	if err = r.WriteFile(Config, cfg("Custom"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = AuditWithInherited(context.Background(), r, r, generic, nil); err == nil ||
		!strings.Contains(err.Error(), "kernel-quirk:AppleCpuPmCfgLock") {
		t.Fatalf("generic target without Create: %v", err)
	}
}

// The embedded copies are the canonical recorded reasons and provenance, byte for byte; a
// reason recorded in one place only would stop an assembly depending on which copy the
// audit happened to read.
func TestEmbeddedReasonsMatchCanonical(t *testing.T) {
	for name, embedded := range map[string][]byte{
		"config-reasons.json":  embeddedReasons,
		"kext-provenance.json": embeddedProvenance,
	} {
		canonical, err := os.ReadFile("../../../internal/install/efi/opencore/data/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if string(canonical) != string(embedded) {
			t.Fatalf("data/%s differs from internal/install/efi/opencore/data/%s; copy the canonical file over it", name, name)
		}
	}
}
