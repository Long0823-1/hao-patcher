package assemble

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lythka/hao/core/delta"
	"github.com/lythka/hao/core/producer"
	"github.com/lythka/hao/plan/schema3"
)

// A container target assembles beside the running system on a shared ESP: the running system's
// (Tahoe's) OpenCore -- EFI/OC before the rEFInd entry, EFI/OC-Tahoe after it, resolved only by
// tahoeOCPath below -- must never be written, and EFI/BOOT is its boot path. The caller
// prepares EFI/OC-GoldenGate (a slim OpenCore derived from Tahoe's) before
// assembly; every OpenCore post then reads and writes that directory and nothing else on the ESP.
// Posts are written against EFI/OC, so the assembler presents them a view in which EFI/OC is a copy
// of EFI/OC-GoldenGate, and remaps their staged outputs and schema3 paths back onto
// EFI/OC-GoldenGate before anything is applied. A destination outside EFI/OC stops the run before
// any write instead of landing on Tahoe's side.
const (
	// postOCDir is the path posts are written against. On a shared ESP it is only ever a
	// private view of goldenGateOCDir (espViewDir/espShimDir), never Tahoe's directory,
	// even though Tahoe's tree also lives at EFI/OC in the initial layout.
	postOCDir       = "EFI/OC"
	goldenGateOCDir = "EFI/OC-GoldenGate"
)

// writesESP reports whether a post item is known to write the ESP: a native post producer whose
// spec writes esp (the OpenCore posts), or a schema3 patch for the EFI part, with an EFI/
// destination, or binding kernel repairs into the OpenCore configuration. A post script is not
// known either way and answers false. After the snapshot a completed ESP post is not kept but run
// again (prepare): the ESP is the one place a person may have restored between runs -- the
// 2026-12-30 container run wrote Tahoe's EFI/OC, the person restored it, and the recorded-complete
// opencore-generic had left nothing in EFI/OC-GoldenGate. Running them again is safe: every ESP
// post sets or deduplicates its config.plist entries (Kernel.Add, Kernel.Patch by comment,
// boot-args, NVRAM delete lists), replaces the kexts it installs, and keeps an identity already
// present, and they run again in set order, so the last writer still wins as in a whole run.
func (a *assembler) writesESP(it item) bool {
	if it.kind == "post" && a.config != nil && a.config.kitDir != "" {
		if op, ok := producer.Default().PostOp(it.recipe); ok {
			if p, found := producer.Default().Get(op); found && slices.Contains(p.Spec().Writes, "esp") {
				return true
			}
		}
	}
	if it.kind != "schema3" && it.kind != "schema3-late" {
		return false
	}
	p := a.schema3Patch(it.recipe)
	if p == nil {
		return false
	}
	if volumeKeyForPatch(p) == "esp" {
		return true
	}
	efi := func(dest string) bool {
		clean := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(dest)), "/")
		return clean == "EFI" || strings.HasPrefix(clean, "EFI/")
	}
	for _, m := range p.Mkdir {
		if efi(m.Path) {
			return true
		}
	}
	for _, ins := range p.Install {
		if efi(ins.To) {
			return true
		}
	}
	for _, ed := range p.Edit {
		if efi(ed.Path) {
			return true
		}
	}
	for _, rm := range p.Remove {
		if efi(rm.Path) {
			return true
		}
	}
	return a.patchHasLateOp(it.recipe, schema3.LateOCBindKernelRepairs)
}

// keepESP reports whether the ESP is shared with the running system (a container target).
func (a *assembler) keepESP() bool {
	return a.target != nil && a.target.keepESP()
}

// guardGoldenGateOC refuses, before any ESP write, unless the caller's EFI/OC-GoldenGate is there
// as its own real directory with a config.plist, distinct from Tahoe's EFI/OC. Without it a post
// would have nowhere safe to write; a link or alias of EFI/OC would write Tahoe's configuration.
func (a *assembler) guardGoldenGateOC() error {
	if !a.keepESP() {
		return nil
	}
	esp := a.mounts["esp"]
	if esp == "" {
		return errors.New("container target: the shared ESP is not mounted; refusing to write OpenCore settings")
	}
	gg := filepath.Join(esp, filepath.FromSlash(goldenGateOCDir))
	st, err := os.Lstat(gg)
	if err != nil {
		return fmt.Errorf("container target: %s is missing (%v); the caller must prepare the Golden Gate OpenCore directory before assembly, and nothing was written to the ESP", goldenGateOCDir, err)
	}
	if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("container target: %s is not a real directory; refusing to write OpenCore settings through it", goldenGateOCDir)
	}
	cfg, err := os.Lstat(filepath.Join(gg, "config.plist"))
	if err != nil || !cfg.Mode().IsRegular() {
		return fmt.Errorf("container target: %s/config.plist is missing or not a regular file; refusing to write OpenCore settings", goldenGateOCDir)
	}
	for _, dir := range tahoeOCDirs {
		if tahoe, err := os.Lstat(filepath.Join(esp, filepath.FromSlash(dir))); err == nil && os.SameFile(st, tahoe) {
			return fmt.Errorf("container target: %s is the running system's %s; refusing to write its OpenCore settings", goldenGateOCDir, dir)
		}
	}
	if _, ambiguous := a.tahoeOCPath(); ambiguous {
		return fmt.Errorf("container target: both %s and %s hold a config.plist; which is the running system's OpenCore is ambiguous, refusing to write OpenCore settings", tahoeOCDirs[0], tahoeOCDirs[1])
	}
	return nil
}

// goldenGateOCPath is the real directory posts write on a shared ESP.
func (a *assembler) goldenGateOCPath() string {
	return filepath.Join(a.mounts["esp"], filepath.FromSlash(goldenGateOCDir))
}

// tahoeOCDirs are the only places the running system's OpenCore may live on a shared ESP:
// EFI/OC-Tahoe when a rEFInd shim occupies EFI/OC (the caller's layout since 2026-12-30, when
// reading only EFI/OC found the shim, no config.plist, and the audit stopped on Tahoe's own
// SSDT-ALS0.aml as unexplained), else EFI/OC itself (the initial layout). tahoeOCPath is the
// single resolver; nothing else may guess between them.
var tahoeOCDirs = []string{"EFI/OC-Tahoe", postOCDir}

// tahoeOCPath resolves the running system's OpenCore directory on the shared ESP: the one
// candidate that is a real directory holding a config.plist and is not the Golden Gate
// directory itself. Exactly one candidate may qualify -- the initial layout qualifies EFI/OC
// only (no OC-Tahoe), the rEFInd layout EFI/OC-Tahoe only (the shim has no config.plist).
// Both qualifying is ambiguous (reported, never silently preferred); none qualifying is "".
func (a *assembler) tahoeOCPath() (dir string, ambiguous bool) {
	gg := a.goldenGateOCPath()
	for _, cand := range tahoeOCDirs {
		p := filepath.Join(a.mounts["esp"], filepath.FromSlash(cand))
		st, err := os.Lstat(p)
		if err != nil || st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			continue
		}
		if gst, err := os.Lstat(gg); err == nil && os.SameFile(st, gst) {
			continue
		}
		cfg, err := os.Lstat(filepath.Join(p, "config.plist"))
		if err != nil || !cfg.Mode().IsRegular() {
			continue
		}
		if dir != "" {
			return "", true
		}
		dir = cand
	}
	return dir, false
}

// inheritedOCConfig is the running system's OpenCore configuration, read only: the choices the
// Golden Gate configuration inherited from it (its SSDTs among them) are the person's own, as
// config-yours.plist's are on a disk of hao's own, so the audit records no reason for them.
// Nil when there is none to read, and nil when the layout is ambiguous: inheriting from a
// guessed directory would exempt unexplained settings, so the audit fails closed instead.
// The Golden Gate directory itself is never the source (tahoeOCPath excludes it): a
// configuration cannot inherit from itself.
func (a *assembler) inheritedOCConfig() []byte {
	if !a.keepESP() || a.mounts["esp"] == "" {
		return nil
	}
	dir, ambiguous := a.tahoeOCPath()
	if ambiguous || dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(a.mounts["esp"], filepath.FromSlash(dir), "config.plist"))
	if err != nil {
		return nil
	}
	return b
}

// espViewDir is the directory a post producer reads as the ESP. On a shared ESP it is a private
// copy whose EFI/OC is EFI/OC-GoldenGate, so a producer reading EFI/OC/config.plist reads the
// Golden Gate configuration, never Tahoe's. The caller removes the copy.
func (a *assembler) espViewDir() (string, func(), error) {
	if !a.keepESP() {
		return a.mounts["esp"], func() {}, nil
	}
	if err := a.guardGoldenGateOC(); err != nil {
		return "", nil, err
	}
	base := a.work
	if base == "" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "esp-view-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := copyTreePlain(a.goldenGateOCPath(), filepath.Join(dir, filepath.FromSlash(postOCDir))); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("container target: reading %s: %w", goldenGateOCDir, err)
	}
	return dir, cleanup, nil
}

// copyTreePlain copies regular files and directories; a link or special file on the FAT ESP is
// refused rather than followed.
func copyTreePlain(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(out, 0o755)
		case d.Type().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
				return err
			}
			return os.WriteFile(out, b, 0o644)
		default:
			return fmt.Errorf("%s is not a regular file or directory", p)
		}
	})
}

// espShimDir is $ESP for a post script on a shared ESP: EFI/OC is a link to EFI/OC-GoldenGate and
// nothing else of the ESP is reachable through it, so a script writing $ESP/EFI/OC writes the
// Golden Gate configuration and one writing elsewhere writes the shim, not Tahoe's ESP.
func (a *assembler) espShimDir() (string, error) {
	if err := a.guardGoldenGateOC(); err != nil {
		return "", err
	}
	base := a.work
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "esp-shim")
	link := filepath.Join(dir, filepath.FromSlash(postOCDir))
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return "", err
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	gg, err := filepath.Abs(a.goldenGateOCPath())
	if err != nil {
		return "", err
	}
	if err := os.Symlink(gg, link); err != nil {
		return "", err
	}
	return dir, nil
}

// remapOCPath moves one post destination from EFI/OC onto EFI/OC-GoldenGate. ok is false for a
// destination a container target must not write at all.
func remapOCPath(p string) (string, bool) {
	p = path.Clean("/" + strings.TrimPrefix(filepath.ToSlash(p), "/"))
	p = strings.TrimPrefix(p, "/")
	if p == postOCDir {
		return goldenGateOCDir, true
	}
	if rest, ok := strings.CutPrefix(p, postOCDir+"/"); ok && rest != "" {
		return goldenGateOCDir + "/" + rest, true
	}
	return "", false
}

// remapESPDelta moves a post producer's staged EFI/OC outputs onto EFI/OC-GoldenGate, in the
// staging folder and in the delta, before the delta is applied. Any entry outside EFI/OC stops
// the run with nothing applied: on a shared ESP that destination is the running system's.
func remapESPDelta(d *delta.Delta, stageDir string) error {
	if d == nil {
		return nil
	}
	for _, e := range d.Entries {
		if _, ok := remapOCPath(e.Path); !ok {
			return fmt.Errorf("container target: post %s would write %s, outside %s; refusing before any ESP write", e.Patch, e.Path, goldenGateOCDir)
		}
	}
	staged := filepath.Join(stageDir, filepath.FromSlash(postOCDir))
	if _, err := os.Lstat(staged); err == nil {
		dst := filepath.Join(stageDir, filepath.FromSlash(goldenGateOCDir))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Rename(staged, dst); err != nil {
			return err
		}
	}
	for i := range d.Entries {
		d.Entries[i].Path, _ = remapOCPath(d.Entries[i].Path)
	}
	d.Canonicalize()
	return nil
}

// filterGoldenGateDelta keeps only the entries already under EFI/OC-GoldenGate (the AppleDouble
// cleanup of a shared ESP): Tahoe's side of the partition is left exactly as found.
func filterGoldenGateDelta(d *delta.Delta) {
	if d == nil {
		return
	}
	d.Entries = slices.DeleteFunc(d.Entries, func(e delta.Entry) bool {
		p := strings.TrimPrefix(filepath.ToSlash(e.Path), "/")
		return p != goldenGateOCDir && !strings.HasPrefix(p, goldenGateOCDir+"/")
	})
}

// remapSchema3PatchForGoldenGate is the patch with every ESP destination moved from EFI/OC onto
// EFI/OC-GoldenGate. EFI/BOOT installs are dropped and named in dropped: that is the running
// system's boot path, and the caller already chainloads the Golden Gate OpenCore. Any other
// destination outside EFI/OC refuses the patch before anything is written.
func remapSchema3PatchForGoldenGate(p *schema3.Patch) (*schema3.Patch, []string, error) {
	out := *p
	var dropped []string
	remap := func(dest string) (string, bool, error) {
		if moved, ok := remapOCPath(dest); ok {
			return moved, true, nil
		}
		clean := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(dest)), "/")
		if clean == "EFI/BOOT" || strings.HasPrefix(clean, "EFI/BOOT/") {
			dropped = append(dropped, dest)
			return "", false, nil
		}
		return "", false, fmt.Errorf("container target: patch %s would write %s, outside %s; refusing before any ESP write", p.ID, dest, goldenGateOCDir)
	}
	out.Mkdir = nil
	for _, m := range p.Mkdir {
		moved, keep, err := remap(m.Path)
		if err != nil {
			return nil, nil, err
		}
		if keep {
			m.Path = moved
			out.Mkdir = append(out.Mkdir, m)
		}
	}
	out.Install = nil
	for _, ins := range p.Install {
		moved, keep, err := remap(ins.To)
		if err != nil {
			return nil, nil, err
		}
		if keep {
			ins.To = moved
			out.Install = append(out.Install, ins)
		}
	}
	out.Edit = nil
	for _, ed := range p.Edit {
		moved, keep, err := remap(ed.Path)
		if err != nil {
			return nil, nil, err
		}
		if keep {
			ed.Path = moved
			out.Edit = append(out.Edit, ed)
		}
	}
	out.Remove = nil
	for _, rm := range p.Remove {
		moved, keep, err := remap(rm.Path)
		if err != nil {
			return nil, nil, err
		}
		if keep {
			rm.Path = moved
			out.Remove = append(out.Remove, rm)
		}
	}
	out.Tests = slices.Clone(p.Tests)
	for i := range out.Tests {
		if moved, ok := remapOCPath(out.Tests[i].Path); ok {
			out.Tests[i].Path = moved
		}
	}
	return &out, dropped, nil
}
