package assemble

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/core/pyjson"
	"github.com/lythka/hao/plan/sys"
)

// tools is how a Target asks and changes macOS: through the assembler, so every command is recorded.
type tools interface {
	run(ctx context.Context, argv ...string) error
	read(ctx context.Context, argv ...string) ([]byte, error)
	plist(ctx context.Context, argv ...string) (engine.Dict, error)
}

// asHost lets the disk rules of engine ask through the same tools.
type asHost struct{ t tools }

func (h asHost) Run(ctx context.Context, argv ...string) ([]byte, error) {
	return h.t.read(ctx, argv...)
}

// Target is what the layers are written to: everything that differs between a raw image file, a whole disk and a
// dedicated APFS container beside the running system. The assembler never names a device or a mount point itself.
type Target interface {
	// Kind is "image", "disk" or "container".
	Kind() string
	// prepare makes the target ready to be partitioned: a new image attached, or a disk accepted and unmounted.
	prepare(ctx context.Context, t tools) error
	// adopt takes what a failed run left, without erasing it.
	adopt(ctx context.Context, t tools) error
	// whole is /dev/diskN once prepared.
	whole() string
	// binding is what every change to the System is checked against: the image file, or the whole disk.
	binding() string
	// attached is a device the build attached and has not released.
	attached() string
	// release gives the target back, once every volume is unmounted.
	release(ctx context.Context, t tools) error
	// record is build.json's "target"; nil for an image, whose record has none.
	record() *pyjson.Object
	// partition makes the GPT/APFS layout; a container target's layout already exists, so it does nothing.
	partition(ctx context.Context, t tools, name string) error
	// espDevice is the ESP partition, store the APFS container's physical store partition.
	espDevice() string
	store() string
	// keepESP: the ESP is an existing OpenCore ESP that bootstrap must not copy the kit ESP over.
	keepESP() bool
}

// partitionDisk makes one GPT: s1 the ESP diskutil adds, s2 the APFS container with its first volume.
func partitionDisk(ctx context.Context, t tools, target Target, name string) error {
	return t.run(ctx, "diskutil", "partitionDisk", target.whole(), "GPT", "APFS", name, "100%")
}

func partition(ctx context.Context, t tools, target Target, name string) error {
	return target.partition(ctx, t, name)
}

func espDevice(t Target) string { return t.espDevice() }

func storeOf(t Target) string { return t.store() }

// targetFor is the configuration's target: exactly one of image, disk and container.
func targetFor(c *Config) (Target, error) {
	named := 0
	for _, v := range []string{c.Image, c.Disk, c.Container} {
		if v != "" {
			named++
		}
	}
	if named != 1 {
		return nil, errors.New("configuration must name exactly one target: image, disk or container")
	}
	if c.Container != "" {
		return &containerTarget{name: engine.Normalize(c.Container), esp: engine.Normalize(c.ESPPartition),
			minimum: c.SizeBytes, confirm: c.ConfirmContainer, sources: c.sources()}, nil
	}
	if c.Disk == "" {
		return &imageTarget{image: c.Image, size: c.SizeBytes}, nil
	}
	policy := engine.Policy(c.DiskPolicy)
	if c.DiskPolicy == "" {
		policy = engine.Internal
	}
	if policy != engine.Internal && policy != engine.External {
		return nil, fmt.Errorf("disk policy %q: one of internal, external", c.DiskPolicy)
	}
	return &diskTarget{name: engine.Normalize(c.Disk), minimum: c.SizeBytes, confirm: c.ConfirmDisk, sources: c.sources(),
		policy: policy, identity: c.Identity}, nil
}

// imageTarget is a new raw image file of SIZE bytes, attached without mounting.
type imageTarget struct {
	image  string
	size   int64
	dev    string
	darwin int // host Darwin major version; >= 26 releases with diskutil eject
}

var wholeDevice = regexp.MustCompile(`^/dev/disk[0-9]+$`)

func diskNumber(dev string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(dev, "/dev/disk"))
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return n
}

func (i *imageTarget) Kind() string { return "image" }
func (i *imageTarget) partition(ctx context.Context, t tools, name string) error {
	return partitionDisk(ctx, t, i, name)
}
func (i *imageTarget) espDevice() string      { return i.dev + "s1" }
func (i *imageTarget) store() string          { return strings.TrimPrefix(i.dev, "/dev/") + "s2" }
func (i *imageTarget) keepESP() bool          { return false }
func (i *imageTarget) whole() string          { return i.dev }
func (i *imageTarget) binding() string        { return i.image }
func (i *imageTarget) attached() string       { return i.dev }
func (i *imageTarget) record() *pyjson.Object { return nil }

func (i *imageTarget) prepare(ctx context.Context, t tools) error {
	if err := os.MkdirAll(filepath.Dir(i.image), 0o755); err != nil {
		return err
	}
	// never a file or link that is there: an image somebody has is not overwritten
	f, err := os.OpenFile(i.image, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(i.size), f.Close()); err != nil {
		return err
	}
	return i.adopt(ctx, t)
}

func (i *imageTarget) adopt(ctx context.Context, t tools) error {
	if st, err := os.Lstat(i.image); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("no image to resume: %s", i.image)
	}
	said, err := t.plist(ctx, "hdiutil", "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-nomount", "-plist", i.image)
	if err != nil {
		return err
	}
	// When attaching an already-partitioned GPT+APFS raw image, hdiutil's system-entities can list
	// the synthesized APFS container whole disk (/dev/disk35) before the physical GPT whole disk
	// (/dev/disk33). Prefer the GUID_partition_scheme entry, falling back to the lowest-numbered
	// whole disk only for unpartitioned (newly created) images.
	dev := ""
	fallback := ""
	for _, e := range said.List("system-entities") {
		row := engine.AsDict(e)
		d := row.Str("dev-entry")
		if !wholeDevice.MatchString(d) {
			continue
		}
		if row.Str("content-hint") == "GUID_partition_scheme" {
			dev = d
			break
		}
		if fallback == "" || diskNumber(d) < diskNumber(fallback) {
			fallback = d
		}
	}
	if dev == "" {
		dev = fallback
	}
	if dev == "" {
		return errors.New("hdiutil attached the image as no whole disk")
	}
	// What attach said is not enough to write to a disk: the list of attached images has to name this file for it.
	info, err := t.plist(ctx, "hdiutil", "info", "-plist")
	if err != nil {
		return err
	}
	if !slices.Contains(engine.ImageDevices(info, i.image), strings.TrimPrefix(dev, "/dev/")) {
		return fmt.Errorf("%s is not listed as the image file %s; nothing was written to it", dev, i.image)
	}
	i.dev = dev
	return nil
}

func (i *imageTarget) release(ctx context.Context, t tools) error {
	var err error
	if i.darwin >= 26 {
		err = t.run(ctx, "diskutil", "eject", i.dev)
	} else {
		err = t.run(ctx, "hdiutil", "detach", i.dev)
	}
	if err != nil {
		return err
	}
	i.dev = ""
	return nil
}

// diskTarget is a whole disk, erased: the Mac's own disk from the installer's Recovery (policy internal), or an external
// SSD (policy external). The container fills the disk, so MINIMUM is the least it must hold.
type diskTarget struct {
	name     string // disk0
	minimum  int64
	confirm  string
	sources  []string
	policy   engine.Policy
	identity *engine.Identity
	accepted string
}

func (d *diskTarget) Kind() string { return "disk" }
func (d *diskTarget) partition(ctx context.Context, t tools, name string) error {
	return partitionDisk(ctx, t, d, name)
}
func (d *diskTarget) espDevice() string { return d.accepted + "s1" }
func (d *diskTarget) store() string     { return strings.TrimPrefix(d.accepted, "/dev/") + "s2" }
func (d *diskTarget) keepESP() bool     { return false }
func (d *diskTarget) whole() string     { return d.accepted }
func (d *diskTarget) binding() string   { return d.accepted }
func (d *diskTarget) attached() string  { return "" }

func (d *diskTarget) release(context.Context, tools) error { return nil }

func (d *diskTarget) record() *pyjson.Object {
	return pyjson.New().Set("kind", "disk").Set("disk", "/dev/"+d.name).Set("policy", string(d.policy)).
		Set("minimum_bytes", d.minimum).Set("accepted", d.accepted != "")
}

// refusal is the first reason this disk may not be erased, or "". The rules and their order are engine.Refusal's (whole
// disk, not virtual, the policy, not the running system by its containers too, large enough, none of hao's own folders),
// then the name the person typed, then the identity the person confirmed.
func (d *diskTarget) refusal(ctx context.Context, t tools) string {
	if why := engine.Refusal(ctx, asHost{t}, d.name, d.policy, d.minimum, d.sources...); why != "" {
		return why
	}
	if d.confirm != d.name {
		return "not confirmed: confirm_disk must be " + d.name
	}
	if d.identity == nil {
		return "not confirmed: the configuration has no identity of the disk the person chose"
	}
	return engine.IdentityRefusal(ctx, asHost{t}, d.name, *d.identity)
}

func (d *diskTarget) refused(why string) error {
	return fmt.Errorf("/dev/%s: %s; refusing", d.name, why)
}

func (d *diskTarget) prepare(ctx context.Context, t tools) error {
	if why := d.refusal(ctx, t); why != "" {
		return d.refused(why)
	}
	containers, err := engine.Containers(ctx, asHost{t}, d.name)
	if err != nil {
		return d.refused("the disk could not be read; reconnect it and try again")
	}
	// The synthesized APFS disks first (unmountDisk of the store may not unmount them), then the disk. What they answer
	// is not trusted; the mount table is.
	names := append([]string{d.name}, containers...)
	for _, name := range append(slices.Clone(containers), d.name) {
		_ = t.run(ctx, "diskutil", "unmountDisk", name)
	}
	table, err := t.read(ctx, "mount")
	if err != nil {
		return d.refused("macOS did not say what is mounted; try again")
	}
	for line := range strings.SplitSeq(string(table), "\n") {
		device, rest, _ := strings.Cut(line, " on ")
		if engine.OnDisk(device, names...) {
			if i := strings.LastIndex(rest, " ("); i >= 0 {
				rest = rest[:i]
			}
			return fmt.Errorf("%s is still mounted at %s", device, rest)
		}
	}
	// Unmounting can take long, and another disk can take the number meanwhile: once more, right before the erase (or
	// before a resumed run uses the disk).
	if why := engine.IdentityRefusal(ctx, asHost{t}, d.name, *d.identity); why != "" {
		return d.refused(why)
	}
	d.accepted = "/dev/" + d.name
	return nil
}

// adopt makes the same checks and unmounts as prepare. The erase is partition's, which a resumed run does not call.
func (d *diskTarget) adopt(ctx context.Context, t tools) error { return d.prepare(ctx, t) }

// containerTarget is an existing APFS container on a disk that also holds the running system: a dedicated partition
// beside Tahoe (GoldenGate Patcher). partition is a no-op (the caller created the container), nothing outside the
// container is erased or unmounted, and the ESP is the disk's existing one (keepESP: bootstrap does not copy the
// kit ESP over it; the caller backs the ESP up before assembly and merges the two OpenCore configurations after).
// prepare refuses unless the container is explicitly confirmed, is not the running system's container, holds no
// existing OS volume group, and its store and the ESP are partitions of the same physical disk. Work folders may
// live on the running system; they may not live in the target container.
type containerTarget struct {
	name      string // disk5, the synthesized APFS container
	esp       string // disk0s1, the existing ESP partition
	minimum   int64
	confirm   string
	sources   []string
	storePart string
	accepted  string // /dev/disk0, the physical whole disk, once accepted
}

var (
	containerName = regexp.MustCompile(`^disk[0-9]+$`)
	partitionName = regexp.MustCompile(`^(disk[0-9]+)s[0-9]+$`)
	osRoles       = []string{"System", "Data", "Preboot", "Recovery", "VM"}
)

func (c *containerTarget) Kind() string     { return "container" }
func (c *containerTarget) whole() string    { return c.accepted }
func (c *containerTarget) binding() string  { return "apfs-container:" + c.name }
func (c *containerTarget) attached() string { return "" }
func (c *containerTarget) espDevice() string {
	return "/dev/" + c.esp
}
func (c *containerTarget) store() string { return c.storePart }
func (c *containerTarget) keepESP() bool { return true }
func (c *containerTarget) release(context.Context, tools) error {
	return nil
}
func (c *containerTarget) partition(context.Context, tools, string) error {
	return nil // the dedicated container already exists; never partitionDisk a disk holding the running system
}
func (c *containerTarget) record() *pyjson.Object {
	return pyjson.New().Set("kind", "container").Set("container", "/dev/"+c.name).Set("esp", "/dev/"+c.esp).
		Set("minimum_bytes", c.minimum).Set("accepted", c.accepted != "")
}

func (c *containerTarget) listing(ctx context.Context, t tools) (engine.Dict, error) {
	list, err := t.plist(ctx, "diskutil", "apfs", "list", "-plist")
	if err != nil {
		return nil, err
	}
	var found []engine.Dict
	for _, row := range list.List("Containers") {
		if r := engine.AsDict(row); r.Str("ContainerReference") == c.name {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("no such APFS container (or ambiguous)")
	}
	return found[0], nil
}

// refusal is the first reason this container may not be assembled into, or "". Reads only.
func (c *containerTarget) refusal(ctx context.Context, t tools, resume bool) string {
	if !containerName.MatchString(c.name) {
		return "not an APFS container name (diskN)"
	}
	if !partitionName.MatchString(c.esp) {
		return "ESP is not a partition name (diskNsM)"
	}
	if c.confirm != c.name {
		return "not confirmed: confirm_container must be " + c.name
	}
	listing, err := c.listing(ctx, t)
	if err != nil {
		return "no such APFS container (or ambiguous)"
	}
	running, err := t.plist(ctx, "diskutil", "info", "-plist", "/")
	if err != nil {
		return "diskutil cannot identify the running system"
	}
	if running.Str("APFSContainerReference") == c.name {
		return "holds the running system"
	}
	stores := listing.List("PhysicalStores")
	if len(stores) != 1 {
		return "expected one physical store"
	}
	store := engine.AsDict(stores[0]).Str("DeviceIdentifier")
	m := partitionName.FindStringSubmatch(store)
	if m == nil {
		return "physical store is not a partition"
	}
	if !strings.HasPrefix(c.esp, m[1]+"s") {
		return "ESP is not on the container's disk"
	}
	if c.esp == store {
		return "ESP is the container's store partition"
	}
	espInfo, err := t.plist(ctx, "diskutil", "info", "-plist", c.esp)
	if err != nil {
		return "diskutil cannot identify the ESP"
	}
	if content := espInfo.Str("Content"); content != "EFI" && content != "Microsoft Basic Data" &&
		espInfo.Str("FilesystemType") != "msdos" && espInfo.Str("FilesystemType") != "vfat" {
		return "ESP partition is not an EFI/FAT partition"
	}
	info, err := t.plist(ctx, "diskutil", "info", "-plist", c.name)
	if err != nil {
		return "diskutil cannot identify the container"
	}
	size := info.Int("TotalSize")
	if size == 0 {
		size = info.Int("Size")
	}
	if size == 0 {
		size = listing.Int("CapacityCeiling")
	}
	if size < c.minimum {
		return fmt.Sprintf("too small: %d bytes, the build needs %d", size, c.minimum)
	}
	volumes := listing.List("Volumes")
	if !resume {
		if len(volumes) != 1 {
			return fmt.Sprintf("container must hold exactly one placeholder volume, holds %d", len(volumes))
		}
		for _, role := range engine.AsDict(volumes[0]).List("Roles") {
			if s, ok := role.(string); ok && slices.Contains(osRoles, s) {
				return "container already holds an OS volume (" + s + ")"
			}
		}
	}
	for _, v := range volumes {
		if engine.AsDict(v).Str("DeviceIdentifier") == running.Str("DeviceIdentifier") {
			return "holds the running system"
		}
	}
	if len(c.sources) > 0 {
		names := []string{c.name}
		for _, v := range volumes {
			names = append(names, engine.AsDict(v).Str("DeviceIdentifier"))
		}
		out, err := t.read(ctx, append([]string{"df", "-P"}, c.sources...)...)
		if err != nil {
			return "diskutil cannot identify the work folders"
		}
		for line := range strings.SplitSeq(string(out), "\n") {
			if strings.HasPrefix(line, "/dev/") && engine.OnDisk(strings.Fields(line)[0], names...) {
				return "holds the build's own work folder or inputs"
			}
		}
	}
	c.storePart = store
	return ""
}

func (c *containerTarget) refused(why string) error {
	return fmt.Errorf("/dev/%s: %s; refusing", c.name, why)
}

func (c *containerTarget) prepare(ctx context.Context, t tools) error {
	if why := c.refusal(ctx, t, false); why != "" {
		return c.refused(why)
	}
	// Unmount only this container's placeholder; the running system and everything else stay mounted.
	listing, err := c.listing(ctx, t)
	if err != nil {
		return c.refused("no such APFS container (or ambiguous)")
	}
	for _, v := range listing.List("Volumes") {
		_ = t.run(ctx, "diskutil", "unmount", engine.AsDict(v).Str("DeviceIdentifier"))
	}
	if why := c.refusal(ctx, t, false); why != "" { // again, right before the layout uses it
		return c.refused(why)
	}
	c.accepted = "/dev/" + partitionName.FindStringSubmatch(c.storePart)[1]
	return nil
}

// adopt takes a failed run's container: the same checks, minus the placeholder rule (its volumes are the run's own).
func (c *containerTarget) adopt(ctx context.Context, t tools) error {
	if why := c.refusal(ctx, t, true); why != "" {
		return c.refused(why)
	}
	c.accepted = "/dev/" + partitionName.FindStringSubmatch(c.storePart)[1]
	return nil
}
