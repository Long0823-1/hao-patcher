package assemble

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/schema3"
)

// A shared ESP (container target): EFI/OC is Tahoe's, EFI/OC-GoldenGate is the caller's slim
// Golden Gate OpenCore. No post may read or write Tahoe's side.

type okRunner struct{}

func (okRunner) Run(context.Context, Call) ([]byte, error) { return nil, nil }

func sharedESP(t *testing.T) (esp string, a *assembler) {
	t.Helper()
	esp = t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(esp, filepath.FromSlash(rel))
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(body), 0o644))
	}
	write("EFI/OC/config.plist", "tahoe-config")
	write("EFI/OC/ACPI/SSDT-ALS0.aml", "als0")
	write("EFI/BOOT/BOOTx64.efi", "tahoe-boot")
	write("EFI/OC-GoldenGate/config.plist", "golden-gate-config")
	cmd := toolsFor(okRunner{})
	cmd.say = func(string) {}
	a = &assembler{
		target: &containerTarget{},
		cmd:    cmd,
		work:   t.TempDir(),
		mounts: map[string]string{"esp": esp},
	}
	return esp, a
}

func readESP(t *testing.T, esp, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(esp, filepath.FromSlash(rel)))
	must(t, err)
	return string(b)
}

func TestGoldenGateOCGuard(t *testing.T) {
	esp, a := sharedESP(t)
	must(t, a.guardGoldenGateOC())

	// Missing Golden Gate directory: refuse before any write.
	must(t, os.RemoveAll(filepath.Join(esp, "EFI/OC-GoldenGate")))
	if err := a.guardGoldenGateOC(); err == nil || !strings.Contains(err.Error(), "OC-GoldenGate is missing") {
		t.Fatalf("missing GG: %v", err)
	}

	// A link to Tahoe's EFI/OC is Tahoe's directory, not Golden Gate's.
	must(t, os.Symlink(filepath.Join(esp, "EFI/OC"), filepath.Join(esp, "EFI/OC-GoldenGate")))
	if err := a.guardGoldenGateOC(); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("linked GG: %v", err)
	}
	must(t, os.Remove(filepath.Join(esp, "EFI/OC-GoldenGate")))

	// A directory without a config.plist is not a prepared Golden Gate OpenCore.
	must(t, os.MkdirAll(filepath.Join(esp, "EFI/OC-GoldenGate"), 0o755))
	if err := a.guardGoldenGateOC(); err == nil || !strings.Contains(err.Error(), "config.plist is missing") {
		t.Fatalf("configless GG: %v", err)
	}

	// A disk/image target has no shared ESP and no guard.
	a.target = &imageTarget{}
	must(t, a.guardGoldenGateOC())
}

// The inherited (Tahoe) configuration the audit exempts: EFI/OC before the rEFInd shim layout,
// EFI/OC-Tahoe after it (EFI/OC then holds only the shim and no config.plist -- reading only
// EFI/OC returned nil and the audit stopped on Tahoe's own SSDT-ALS0.aml, 2026-12-30).
func TestInheritedOCConfigLayouts(t *testing.T) {
	esp, a := sharedESP(t)
	if got := string(a.inheritedOCConfig()); got != "tahoe-config" {
		t.Fatalf("EFI/OC layout: %q", got)
	}
	// rEFInd shim layout: Tahoe renamed to OC-Tahoe, EFI/OC is the shim.
	must(t, os.Rename(filepath.Join(esp, "EFI/OC"), filepath.Join(esp, "EFI/OC-Tahoe")))
	must(t, os.MkdirAll(filepath.Join(esp, "EFI/OC"), 0o755))
	must(t, os.WriteFile(filepath.Join(esp, "EFI/OC/refind.conf"), []byte("shim"), 0o644))
	if got := string(a.inheritedOCConfig()); got != "tahoe-config" {
		t.Fatalf("OC-Tahoe layout: %q", got)
	}
	// Both holding a config.plist is ambiguous: never silently prefer one. The guard
	// refuses before any write and inheritance is nil (the audit fails closed).
	must(t, os.WriteFile(filepath.Join(esp, "EFI/OC/config.plist"), []byte("other-config"), 0o644))
	if got := a.inheritedOCConfig(); got != nil {
		t.Fatalf("ambiguous layout inherited: %q", got)
	}
	if err := a.guardGoldenGateOC(); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous layout guard: %v", err)
	}
	must(t, os.Remove(filepath.Join(esp, "EFI/OC/config.plist")))
	// Neither present: nil, and the Golden Gate config is never its own inheritance.
	must(t, os.RemoveAll(filepath.Join(esp, "EFI/OC-Tahoe")))
	if got := a.inheritedOCConfig(); got != nil {
		t.Fatalf("no Tahoe config: %q", got)
	}
	// A non-container target has no shared ESP and inherits nothing.
	a.target = &imageTarget{}
	if got := a.inheritedOCConfig(); got != nil {
		t.Fatalf("image target: %q", got)
	}
}

func TestRemapESPDelta(t *testing.T) {
	stage := t.TempDir()
	p := filepath.Join(stage, "EFI/OC/config.plist")
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte("cfg"), 0o644))
	d := &delta.Delta{Part: delta.PartEFI, Entries: []delta.Entry{
		{Path: "EFI/OC/config.plist", Verb: delta.VerbModified, Patch: "hao-opencore"},
		{Path: "EFI/OC/Kexts/HaoExec.kext/Contents/MacOS/HaoExec", Verb: delta.VerbAdded, Patch: "hao-opencore"},
	}}
	must(t, remapESPDelta(d, stage))
	for _, e := range d.Entries {
		if !strings.HasPrefix(e.Path, "EFI/OC-GoldenGate/") {
			t.Fatalf("entry not remapped: %s", e.Path)
		}
	}
	if b, err := os.ReadFile(filepath.Join(stage, "EFI/OC-GoldenGate/config.plist")); err != nil || string(b) != "cfg" {
		t.Fatalf("staged file not moved: %q %v", b, err)
	}

	// A destination on Tahoe's side refuses the whole delta, staged files unmoved.
	bad := &delta.Delta{Part: delta.PartEFI, Entries: []delta.Entry{
		{Path: "EFI/OC/config.plist", Verb: delta.VerbModified, Patch: "x"},
		{Path: "EFI/BOOT/BOOTx64.efi", Verb: delta.VerbAdded, Patch: "x"},
	}}
	if err := remapESPDelta(bad, stage); err == nil || !strings.Contains(err.Error(), "outside EFI/OC-GoldenGate") {
		t.Fatalf("BOOT entry: %v", err)
	}
	if bad.Entries[0].Path != "EFI/OC/config.plist" {
		t.Fatalf("refused delta was rewritten: %s", bad.Entries[0].Path)
	}
}

func TestFilterGoldenGateDelta(t *testing.T) {
	d := &delta.Delta{Part: delta.PartEFI, Entries: []delta.Entry{
		{Path: "EFI/OC/._config.plist", Verb: delta.VerbRemoved},
		{Path: "EFI/OC-GoldenGate/._config.plist", Verb: delta.VerbRemoved},
		{Path: "EFI/BOOT/._BOOTx64.efi", Verb: delta.VerbRemoved},
	}}
	filterGoldenGateDelta(d)
	if len(d.Entries) != 1 || d.Entries[0].Path != "EFI/OC-GoldenGate/._config.plist" {
		t.Fatalf("entries %v", d.Entries)
	}
}

func TestSchema3PatchOnSharedESPWritesGoldenGateOnly(t *testing.T) {
	esp, a := sharedESP(t)
	base, err := schema3.LoadFile(filepath.Join("..", "..", "patches", "efi", "opencore-base.patch.json"))
	must(t, err)
	a.build = &Build{Schema3Source: schema3.MapSource{
		"opencore:X64/EFI/BOOT/BOOTx64.efi":           []byte("bootx64"),
		"opencore:X64/EFI/OC/OpenCore.efi":            []byte("opencore"),
		"opencore:X64/EFI/OC/Drivers/OpenRuntime.efi": []byte("openruntime"),
		"opencore:X64/EFI/OC/Drivers/OpenHfsPlus.efi": []byte("openhfsplus"),
		"opencore:base/config.plist":                  []byte("base-config"),
	}}
	must(t, a.applySchema3Patch(context.Background(), nil, base))
	if got := readESP(t, esp, "EFI/OC/config.plist"); got != "tahoe-config" {
		t.Fatalf("Tahoe config written: %q", got)
	}
	if got := readESP(t, esp, "EFI/BOOT/BOOTx64.efi"); got != "tahoe-boot" {
		t.Fatalf("Tahoe boot path written: %q", got)
	}
	if got := readESP(t, esp, "EFI/OC-GoldenGate/OpenCore.efi"); got != "opencore" {
		t.Fatalf("Golden Gate OpenCore.efi: %q", got)
	}
	if _, err := os.Stat(filepath.Join(esp, "EFI/OC/OpenCore.efi")); !os.IsNotExist(err) {
		t.Fatalf("OpenCore.efi landed in Tahoe's EFI/OC: %v", err)
	}
	// The patch as loaded is unchanged for the next target.
	for _, ins := range base.Install {
		if strings.HasPrefix(ins.To, "EFI/OC-GoldenGate") {
			t.Fatalf("loaded patch mutated: %s", ins.To)
		}
	}
}

func TestSchema3PatchOutsideOCRefusedOnSharedESP(t *testing.T) {
	_, a := sharedESP(t)
	p := &schema3.Patch{ID: "x", Part: delta.PartEFI, Stage: schema3.StageEFI,
		Install: []schema3.InstallItem{{To: "EFI/Microsoft/Boot/bootmgfw.efi", From: "opencore:x"}}}
	if err := a.applySchema3Patch(context.Background(), nil, p); err == nil ||
		!strings.Contains(err.Error(), "outside EFI/OC-GoldenGate") {
		t.Fatalf("outside destination: %v", err)
	}
}

// The native opencore-generic post (the one that minted a new SMBIOS identity in Tahoe's config):
// on a shared ESP it reads and writes EFI/OC-GoldenGate only. The producer is register_test.go's
// double, which reads EFI/OC/config.plist from its esp view and stages EFI/OC outputs.
func TestNativeGenericPostOnSharedESP(t *testing.T) {
	esp, a := sharedESP(t)
	rep := &work.Report{}
	must(t, a.runNativePost(context.Background(), rep,
		item{recipe: "opencore-generic", kind: "post", folder: t.TempDir()}, map[string]string{}))

	if got := readESP(t, esp, "EFI/OC/config.plist"); got != "tahoe-config" {
		t.Fatalf("Tahoe config written: %q", got)
	}
	if _, err := os.Stat(filepath.Join(esp, "EFI/OC/Kexts/VirtualSMC.kext")); !os.IsNotExist(err) {
		t.Fatalf("VirtualSMC landed in Tahoe's EFI/OC: %v", err)
	}
	// The producer read the Golden Gate config (not Tahoe's) and its rewrite landed there.
	if got := readESP(t, esp, "EFI/OC-GoldenGate/config.plist"); got != "golden-gate-config\n<!-- generic -->" {
		t.Fatalf("Golden Gate config: %q", got)
	}
	if got := readESP(t, esp, "EFI/OC-GoldenGate/Kexts/VirtualSMC.kext/Contents/MacOS/VirtualSMC"); got != "smc" {
		t.Fatalf("Golden Gate VirtualSMC: %q", got)
	}
}

// After the snapshot, a completed post known to write the ESP is not kept: it runs again, because
// the ESP may have been restored since the failed run (2026-12-30: opencore-generic was recorded
// complete but had written Tahoe's EFI/OC, which the person then restored, leaving
// EFI/OC-GoldenGate without it). A completed Data post is kept, and a post script, whose writes
// are not known, is kept as before.
func TestAfterSnapshotESPPostsRunAgainNotKept(t *testing.T) {
	c := fixtureConfig(t, "/local-b")
	posts := append(slices.Clone(c.raw.List("posts")),
		pyjson.New().Set("name", "opencore-generic").Set("folder", "/staged/posts/opencore-generic"))
	c = c.with("posts", posts)
	c.kitDir = "/kit" // the native producer runs opencore-generic
	p := priorAt(t, "/local-a", "posts", "post esp!", "post opencore-generic!")
	p.raw.Set("snapshot", pyjson.New().Set("volume_uuid", "SYSTEM-UUID").
		Set("snapshots", []any{}).Set("sealed", nil))
	p.raw.Obj("configuration").Set("posts", posts)
	b := &Build{Config: c, Runner: &imageFake{}, CheckKit: Unchecked("a test"),
		Prior: p, AfterSnapshot: true}
	a, start, err := b.prepare()
	must(t, err)
	if Layers[start].Name != "posts" {
		t.Fatalf("start %s, want posts", Layers[start].Name)
	}
	if a.kept["post opencore-generic"] {
		t.Fatalf("ESP post kept, want run again: kept %v", a.kept)
	}
	if !a.kept["post esp"] || len(a.kept) != 1 {
		t.Fatalf("kept %v, want only the script post", a.kept)
	}
}

// writesESP knows the native OpenCore posts and schema3 EFI patches, and nothing else.
func TestWritesESP(t *testing.T) {
	c := fixtureConfig(t, "/local-b")
	c.kitDir = "/kit"
	a := &assembler{config: c, schema3ByID: map[string]*schema3.Patch{
		"efi-patch": {ID: "efi-patch", Stage: schema3.StageEFI, Part: delta.PartEFI},
		"data-patch": {ID: "data-patch", Stage: schema3.StagePost,
			Install: []schema3.InstallItem{{To: "Library/LaunchDaemons/x.plist"}}},
		"oc-edit": {ID: "oc-edit", Stage: schema3.StagePost,
			Edit: []schema3.EditTarget{{Path: "EFI/OC/config.plist"}}},
		"bind": {ID: "bind", Stage: schema3.StagePost,
			Late: []schema3.LateOp{{Op: schema3.LateOCBindKernelRepairs}}},
	}}
	for _, tc := range []struct {
		it   item
		want bool
	}{
		{item{recipe: "opencore-generic", kind: "post"}, true},
		{item{recipe: "esp", kind: "post", script: "/staged/posts/esp/apply.sh"}, false},
		{item{recipe: "efi-patch", kind: "schema3"}, true},
		{item{recipe: "data-patch", kind: "schema3"}, false},
		{item{recipe: "oc-edit", kind: "schema3"}, true},
		{item{recipe: "bind", kind: "schema3-late"}, true},
		{item{recipe: "unknown", kind: "schema3"}, false},
	} {
		if got := a.writesESP(tc.it); got != tc.want {
			t.Errorf("writesESP(%+v) = %v, want %v", tc.it, got, tc.want)
		}
	}
	// Without a kit the native post does not run (its script would), so it is not known to
	// write the ESP and stays kept.
	c.kitDir = ""
	if a.writesESP(item{recipe: "opencore-generic", kind: "post"}) {
		t.Error("script-run generic post claimed as ESP writer")
	}
}
