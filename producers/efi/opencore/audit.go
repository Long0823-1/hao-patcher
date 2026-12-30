package opencore

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"howett.net/plist"

	"github.com/lythka/hao/core/work"
)

type dict = map[string]any

func section(d dict, keys ...string) dict {
	for _, k := range keys {
		d, _ = d[k].(dict)
	}
	return d
}
func pyValue(v any) string {
	switch v := v.(type) {
	case []byte:
		return hex.EncodeToString(v)
	case bool:
		if v {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	default:
		return fmt.Sprint(v)
	}
}

// elements is every OpenCore choice the audit holds to a recorded reason, one key per choice:
// enabled Kernel.Add kexts (kext:), Kernel.Patch entries (kernel-patch:, by comment), Kernel.Block
// entries (kernel-block:), ACPI.Add tables (acpi:), DeviceProperties.Add paths (device:, the path
// only: the properties on a path the running system already drives are its own, and hao's posts set
// none), Kernel.Emulate (kernel-emulate: DummyPowerManagement on, a non-empty Cpuid1Data/Cpuid1Mask
// with its value), Kernel/Booter/UEFI quirks on (kernel-quirk:/booter-quirk:/uefi-quirk:, an integer
// quirk with its value), Misc.Security settings (security:, with the value, the picker password
// excepted), NVRAM Add variables (nvram-add:, csr-active-config/revblock/revpatch with the value;
// boot-args by presence only, each argument hao adds carrying its reason in the recipe that adds
// it) and Delete variables (nvram-delete:), and NVRAM WriteFlash (nvram:WriteFlash=, absent
// included). Sections a container target clones from the running system and no post rewrites
// (ACPI Patch/Delete, Kernel.Force, UEFI Drivers, Misc Entries/Tools, PlatformInfo) are not
// choices hao makes and carry no key. A key the person's own configuration already has
// (config-yours.plist, or the running system's configuration on a shared ESP) is inherited and
// needs no reason, in every category alike; a key hao or the caller added needs a recorded reason
// (config-reasons.json, the target's opencore_reasons, or the copy embedded below), and an enabled
// kext hao added needs a provenance pin besides. A value-sensitive key (security, csr, an integer
// quirk, Cpuid) is inherited only at the same value: changing it is a new choice.
func elements(d dict) (map[string]bool, error) {
	set := map[string]bool{}
	for _, op := range []struct{ section, table, field, prefix string }{{"Kernel", "Add", "BundlePath", "kext:"}, {"Kernel", "Patch", "Comment", "kernel-patch:"}, {"Kernel", "Block", "Identifier", "kernel-block:"}, {"ACPI", "Add", "Path", "acpi:"}} {
		rows, _ := section(d, op.section)[op.table].([]any)
		for _, item := range rows {
			row, ok := item.(dict)
			if !ok {
				return nil, errors.New("invalid OpenCore entry")
			}
			if row["Enabled"] == true {
				name, ok := row[op.field].(string)
				if !ok {
					name = "?"
				}
				set[op.prefix+name] = true
			}
		}
	}
	for name := range section(d, "DeviceProperties", "Add") {
		set["device:"+name] = true
	}
	// Kernel.Emulate is where OpenCore reads DummyPowerManagement; under Kernel.Quirks the same
	// name is an inert entry the caller preparing OC-GoldenGate records, and the quirk loop below
	// keys it as kernel-quirk:DummyPowerManagement. Both spellings need a recorded reason, so
	// correcting the placement does not walk past the audit.
	emulate := section(d, "Kernel", "Emulate")
	if emulate["DummyPowerManagement"] == true {
		set["kernel-emulate:DummyPowerManagement"] = true
	}
	for _, k := range []string{"Cpuid1Data", "Cpuid1Mask"} {
		if v, ok := emulate[k].([]byte); ok && len(v) > 0 {
			set["kernel-emulate:"+k+"="+hex.EncodeToString(v)] = true
		}
	}
	for _, s := range []string{"Kernel", "Booter", "UEFI"} {
		for k, v := range section(d, s, "Quirks") {
			key := strings.ToLower(s) + "-quirk:" + k
			switch n := v.(type) {
			case bool:
				if n {
					set[key] = true
				}
			case int64:
				if n > 0 {
					set[fmt.Sprintf("%s=%d", key, n)] = true
				}
			case uint64:
				if int64(n) > 0 {
					set[fmt.Sprintf("%s=%d", key, n)] = true
				}
			}
		}
	}
	for k, v := range section(d, "Misc", "Security") {
		if k != "PasswordHash" && k != "PasswordSalt" {
			set["security:"+k+"="+pyValue(v)] = true
		}
	}
	for guid, v := range section(d, "NVRAM", "Add") {
		keys, ok := v.(dict)
		if !ok {
			return nil, errors.New("invalid NVRAM Add")
		}
		for k, v := range keys {
			key := "nvram-add:" + guid + ":" + k
			if k == "csr-active-config" || k == "revblock" || k == "revpatch" {
				key += "=" + pyValue(v)
			}
			set[key] = true
		}
	}
	for guid, v := range section(d, "NVRAM", "Delete") {
		keys, ok := v.([]any)
		if !ok {
			return nil, errors.New("invalid NVRAM Delete")
		}
		for _, k := range keys {
			set["nvram-delete:"+guid+":"+pyValue(k)] = true
		}
	}
	set["nvram:WriteFlash="+pyValue(section(d, "NVRAM")["WriteFlash"])] = true
	return set, nil
}
func readCfg(esp *os.Root, name string) (dict, error) {
	b, err := esp.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var d dict
	_, err = plist.Unmarshal(b, &d)
	return d, err
}

type provenance struct {
	Kind, Source string
	Files        map[string]string
}
type overrides struct {
	Reasons map[string]string     `json:"opencore_reasons"`
	Kexts   map[string]provenance `json:"kext_provenance"`
	Generic bool                  `json:"opencore_generic"`
}

// The recorded reasons and kext provenance hao itself ships, embedded so a kit staged before a
// reason was recorded does not stop an assembly one unexplained choice at a time (2026-12-30:
// DummyPowerManagement, recorded after the kit was built, stopped the container assembly in
// post hao-opencore although hao-assemble was current; the audit read the kit's older
// src/config-reasons.json). The canonical files are internal/install/efi/opencore/data/, staged
// into the kit as src/config-reasons.json and src/kext-provenance.json; the copies under data/
// here must stay byte-identical to them (TestEmbeddedReasonsMatchCanonical). The recipe's files
// are still read and win over the embedded copy, and the target's overrides win over both, so a
// kit carrying a newer kext keeps its own pin.
//
//go:embed data/config-reasons.json
var embeddedReasons []byte

//go:embed data/kext-provenance.json
var embeddedProvenance []byte

// apfsOnlyScanPolicy reports whether KEY is a Misc.Security ScanPolicy in the
// picker-narrowing standard's APFS-only shape: OC_SCAN_FILE_SYSTEM_LOCK and
// OC_SCAN_DEVICE_LOCK set, OC_SCAN_ALLOW_FS_APFS allowed, and the HFS, ESP,
// NTFS and EXT filesystem bits cleared. Device bits are the running system's
// own and stay as they are, so they are not part of the shape.
func apfsOnlyScanPolicy(key string) bool {
	value, ok := strings.CutPrefix(key, "security:ScanPolicy=")
	if !ok {
		return false
	}
	policy, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return false
	}
	const (
		fsLock     = 0x00000001
		deviceLock = 0x00000002
		allowAPFS  = 0x00000100
		allowOther = 0x00000200 | 0x00000400 | 0x00000800 | 0x00001000 // HFS, ESP, NTFS, EXT
	)
	return policy&(fsLock|deviceLock|allowAPFS) == fsLock|deviceLock|allowAPFS &&
		policy&allowOther == 0
}

// Audit checks every configured choice and every enabled third-party kext against the recipe and target pins.
func Audit(ctx context.Context, esp, recipe *os.Root, target []byte) error {
	return AuditWithInherited(ctx, esp, recipe, target, nil)
}

// AuditWithInherited is Audit on a shared ESP: INHERITED is the running system's OpenCore
// configuration the audited one was derived from. A choice already enabled there (Tahoe's own
// SSDT-ALS0.aml among them, in every category elements keys) is the person's own, as
// config-yours.plist's choices are, so it needs no recorded reason and its kext no provenance
// pin; a choice hao or the caller added on top (DummyPowerManagement, the iGPU device path, the
// generic quirks) still needs its recorded reason, and its kext a pin.
func AuditWithInherited(ctx context.Context, esp, recipe *os.Root, target, inherited []byte) error {
	var model overrides
	if len(target) > 0 {
		if err := json.Unmarshal(target, &model); err != nil {
			return err
		}
	}
	read := func(p string, out any) error {
		b, err := recipe.ReadFile(p)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, out)
	}
	reasons := map[string]string{}
	prov := map[string]provenance{}
	if err := json.Unmarshal(embeddedReasons, &reasons); err != nil {
		return err
	}
	if err := json.Unmarshal(embeddedProvenance, &prov); err != nil {
		return err
	}
	recipeReasons := map[string]string{}
	recipeProv := map[string]provenance{}
	if err := read("config-reasons.json", &recipeReasons); err != nil {
		return err
	}
	if err := read("kext-provenance.json", &recipeProv); err != nil {
		return err
	}
	maps.Copy(reasons, recipeReasons)
	maps.Copy(prov, recipeProv)
	maps.Copy(reasons, model.Reasons)
	maps.Copy(prov, model.Kexts)
	for k, v := range reasons {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("empty reason for %s", k)
		}
	}
	cfg, err := readCfg(esp, Config)
	if err != nil {
		return err
	}
	choices, err := elements(cfg)
	if err != nil {
		return err
	}
	own := map[string]bool{}
	previous, err := readCfg(esp, "EFI/OC/config-yours.plist")
	if err == nil {
		own, err = elements(previous)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(inherited) > 0 {
		var from dict
		if _, err := plist.Unmarshal(inherited, &from); err != nil {
			return fmt.Errorf("the inherited OpenCore configuration cannot be read: %w", err)
		}
		inheritedChoices, err := elements(from)
		if err != nil {
			return fmt.Errorf("the inherited OpenCore configuration cannot be read: %w", err)
		}
		maps.Copy(own, inheritedChoices)
	}
	generic := model.Generic && section(cfg, "PlatformInfo")["UpdateSMBIOSMode"] == "Create"
	bundles := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(choices)) {
		if own[key] {
			continue
		}
		reason, ok := reasons[key]
		if !ok && apfsOnlyScanPolicy(key) {
			// The picker-narrowing standard keeps the device types the
			// running system already scanned, so its APFS-only ScanPolicy
			// value is machine-dependent and cannot be recorded value by
			// value; the family reason covers exactly the APFS-only shape
			// (locks set, APFS allowed, HFS/ESP/NTFS/EXT cleared) and no
			// other policy.
			reason, ok = reasons["security:ScanPolicy=APFS-only"]
		}
		if !ok || !generic && strings.HasPrefix(reason, "generic image only") {
			return fmt.Errorf("no applicable recorded reason for %s", key)
		}
		if b, ok := strings.CutPrefix(key, "kext:"); ok {
			top, _, _ := strings.Cut(b, "/Contents/")
			if !fs.ValidPath(top) {
				return fmt.Errorf("invalid kext path %s", top)
			}
			bundles[top] = true
		}
	}
	for _, b := range slices.Sorted(maps.Keys(bundles)) {
		pin, ok := prov[b]
		if !ok {
			return fmt.Errorf("%s has no source recorded", b)
		}
		if pin.Kind == "hao" {
			continue
		}
		dir := path.Join(kextDir, b)
		have := map[string]string{}
		err := fs.WalkDir(esp.FS(), dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			st, err := esp.Stat(p)
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() {
				return nil
			}
			f, err := esp.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			sum, err := work.HashAt(ctx, f, 0, st.Size(), nil)
			if err != nil {
				return err
			}
			have[strings.TrimPrefix(p, dir+"/")] = sum
			return nil
		})
		if err != nil {
			return err
		}
		if !maps.Equal(pin.Files, have) {
			var changed []string
			for k, want := range pin.Files {
				if have[k] != want {
					changed = append(changed, k)
				}
			}
			for k := range have {
				if _, ok := pin.Files[k]; !ok {
					changed = append(changed, k)
				}
			}
			slices.Sort(changed)
			return fmt.Errorf("%s differs from its recorded source %s (%s)", b, pin.Source, strings.Join(changed[:min(5, len(changed))], ", "))
		}
	}
	return nil
}

// DropAppleDouble removes the ._ AppleDouble files macOS creates on FAT32 volumes for
// extended attributes (such as com.apple.provenance on macOS 27 FSKit msdos mounts).
func DropAppleDouble(ctx context.Context, root *os.Root) error {
	_, err := dropAppleDouble(ctx, root)
	return err
}

func dropAppleDouble(ctx context.Context, root *os.Root) ([]string, error) {
	var junk []string
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if cerr := context.Cause(ctx); cerr != nil {
			return cerr
		}
		if !d.IsDir() && strings.HasPrefix(path.Base(p), "._") {
			junk = append(junk, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, p := range junk {
		if err := root.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return junk, nil
}
