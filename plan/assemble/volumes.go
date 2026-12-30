package assemble

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lythka/hao/plan/sys"
)

// Attempts of a volume unmount before it is forced: a Recovery's mds or fseventsd may hold a volume for a moment.
const unmountTries = 4

// unmountBackoff returns the pause after attempt TRY (1-based) fails. Fast early retries let transient mds/fseventsd
// holds clear in 250–750 ms instead of stalling several seconds at a flat interval.
func unmountBackoff(try int) time.Duration {
	switch try {
	case 1:
		return 250 * time.Millisecond
	case 2:
		return 500 * time.Millisecond
	case 3:
		return 1 * time.Second
	default:
		return 2 * time.Second
	}
}

// containerInfo is the APFS container on the target's store, as diskutil lists it now.
func (a *assembler) containerInfo(ctx context.Context) (engine.Dict, error) {
	list, err := a.cmd.plist(ctx, "diskutil", "apfs", "list", "-plist")
	if err != nil {
		return nil, err
	}
	store := storeOf(a.target)
	for _, c := range list.List("Containers") {
		row := engine.AsDict(c)
		for _, s := range row.List("PhysicalStores") {
			if engine.AsDict(s).Str("DeviceIdentifier") == store {
				return row, nil
			}
		}
	}
	return nil, fmt.Errorf("no APFS container on %s", store)
}

func volumeIDs(container engine.Dict) map[string]engine.Dict {
	out := map[string]engine.Dict{}
	for _, v := range container.List("Volumes") {
		row := engine.AsDict(v)
		out[row.Str("DeviceIdentifier")] = row
	}
	return out
}

// uuidOf is a volume's UUID in a container's list.
func uuidOf(row engine.Dict) string {
	if u := row.Str("APFSVolumeUUID"); u != "" {
		return u
	}
	return row.Str("VolumeUUID")
}

// addVolume adds one volume to the container and remembers the device and UUID it got: exactly one new volume, or it
// stops.
func (a *assembler) addVolume(ctx context.Context, key string, add func() error) error {
	info, err := a.containerInfo(ctx)
	if err != nil {
		return err
	}
	before := volumeIDs(info)
	if err := add(); err != nil {
		return err
	}
	if info, err = a.containerInfo(ctx); err != nil {
		return err
	}
	var added []engine.Dict
	for _, v := range info.List("Volumes") {
		if row := engine.AsDict(v); before[row.Str("DeviceIdentifier")] == nil {
			added = append(added, row)
		}
	}
	if len(added) != 1 {
		return fmt.Errorf("addVolume did not create exactly one %s volume", key)
	}
	a.setDevice(key, added[0].Str("DeviceIdentifier"))
	a.uuids[key] = uuidOf(added[0])
	return nil
}

func (a *assembler) plainVolume(ctx context.Context, key, name, role string) error {
	return a.addVolume(ctx, key, func() error {
		return a.cmd.run(ctx, "diskutil", "apfs", "addVolume", a.container, "APFS", name, "-role", role, "-nomount")
	})
}

// setBorrowed records whether KEY's mount is somebody else's, which this run uses as found and never unmounts.
func (a *assembler) setBorrowed(key string, borrowed bool) {
	if a.borrowed == nil {
		a.borrowed = map[string]bool{}
	}
	if borrowed {
		a.borrowed[key] = true
	} else {
		delete(a.borrowed, key)
	}
}

// forgetRoot drops this program's open handle on KEY: the mount it was opened through is gone or has moved.
func (a *assembler) forgetRoot(key string) {
	a.rootMu.Lock()
	if r := a.roots[key]; r != nil {
		r.Close()
		delete(a.roots, key)
	}
	a.rootMu.Unlock()
}

// mount mounts KEY where the assembler expects it. The ESP is the exception: it is the disk's existing partition,
// which the user may keep mounted (an OpenCore ESP at /Volumes/EFI, automounted at login). Mounting it again is
// refused "Resource busy", and unmounting the user's mount is not this run's to do: an ESP that is already mounted
// is borrowed at the mount point it has, and only an ESP this run mounts itself is unmounted again at the end.
func (a *assembler) mount(ctx context.Context, key string) error {
	if key == "esp" {
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", a.devices[key])
		if err != nil {
			return err
		}
		if actual := info.Str("MountPoint"); actual != "" {
			if device := info.Str("DeviceIdentifier"); device != "" &&
				device != strings.TrimPrefix(a.devices[key], "/dev/") {
				return fmt.Errorf("the ESP %s is %s mounted at %s: not the partition named", a.devices[key], device, actual)
			}
			if slices.Contains(a.mounted, key) && !a.borrowed[key] && samePath(actual, a.mounts[key]) {
				return nil // this run mounted it there itself; close unmounts it
			}
			already := a.borrowed[key] && samePath(actual, a.mounts[key])
			if !samePath(actual, a.mounts[key]) {
				a.forgetRoot(key)
			}
			a.mounts[key] = actual
			a.setBorrowed(key, true)
			if !slices.Contains(a.mounted, key) {
				a.mounted = append(a.mounted, key)
			}
			if !already {
				a.cmd.say(fmt.Sprintf("ESP %s is already mounted at %s: using that mount, and leaving it mounted",
					a.devices[key], actual))
			}
			return nil
		}
		// Not mounted: this run mounts it, at its own mount point (never a borrowed one that has gone),
		// and close unmounts it again.
		a.setBorrowed(key, false)
		if home := a.mountHome[key]; home != "" {
			if !samePath(home, a.mounts[key]) {
				a.forgetRoot(key)
			}
			a.mounts[key] = home
		}
	} else if slices.Contains(a.mounted, key) {
		return nil // mounted by this run already (an adopted group-volumes, then the layer itself)
	}
	destination := a.mounts[key]
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	var err error
	if key == "esp" {
		if a.modernDiskutil() {
			// macOS 27+ (Darwin 26+) mounts FAT through FSKit; msdosfs.kext is deprecated and refused.
			err = a.cmd.run(ctx, "diskutil", "mount", "-mountOptions", "nobrowse", "-mountPoint", destination, a.devices[key])
		} else {
			// macOS 26 Tahoe and earlier (builder VM, Recovery): direct FAT mount avoids FSKit activation timeout.
			err = a.cmd.run(ctx, "/sbin/mount_msdos", "-o", "nobrowse", a.devices[key], destination)
		}
	} else {
		err = a.cmd.run(ctx, "diskutil", "mount", "-mountOptions", "nobrowse", "-mountPoint", destination, a.devices[key])
	}
	if err != nil {
		return err
	}
	if !slices.Contains(a.mounted, key) {
		a.mounted = append(a.mounted, key)
	}
	if key != "esp" { // FAT has no Unix ownership; diskutil returns -69860
		return a.cmd.run(ctx, "diskutil", "enableOwnership", destination)
	}
	return nil
}

func (a *assembler) mountSystemReadonly(ctx context.Context) error {
	if err := os.MkdirAll(a.mounts["system"], 0o755); err != nil {
		return err
	}
	if err := a.cmd.run(ctx, "mount", "-o", "nobrowse,rdonly", "-t", "apfs", "/dev/"+a.devices["system"], a.mounts["system"]); err != nil {
		return err
	}
	a.mounted = append(a.mounted, "system")
	return nil
}

// alreadyUnmounted is diskutil answering an unmount of a volume that is not mounted: exit status 1 with
// "diskNsM was already unmounted". The state the caller wants already holds (a container target's prepare
// unmounts its placeholder before the layout step asks again), so it is success, not a refusal to retry.
func alreadyUnmounted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "was already unmounted")
}

// unmount unmounts WHAT (a mount point or a device), again after a pause while a process holds it, then forced: the
// callers mount the volume again themselves, so nothing is lost by forcing.
func (a *assembler) unmount(ctx context.Context, what string) error {
	for try := 1; try <= unmountTries; try++ {
		if err := a.cmd.run(ctx, "diskutil", "unmount", what); err == nil || alreadyUnmounted(err) {
			return nil
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		a.cmd.say(fmt.Sprintf("unmount of %s refused (attempt %d of %d): the dissenter is in the line above", what, try, unmountTries))
		if err := a.build.pause(ctx, unmountBackoff(try)); err != nil {
			return err
		}
	}
	if err := a.cmd.run(ctx, "diskutil", "unmount", "force", what); err != nil && !alreadyUnmounted(err) {
		return err
	}
	return nil
}

// unmountVolume unmounts KEY's volume (WHAT: its mount point or device) and forgets the mount. This program's own handle
// on the volume goes first: an open folder makes diskutil refuse, "dissented by" this program. A borrowed mount is
// only forgotten, never unmounted: it was mounted before this run and stays mounted after it.
func (a *assembler) unmountVolume(ctx context.Context, key, what string) error {
	a.forgetRoot(key)
	if a.borrowed[key] {
		a.unmounted(key)
		return nil
	}
	if err := a.unmount(ctx, what); err != nil {
		return err
	}
	a.unmounted(key)
	return nil
}

// refreshMount mounts KEY where the assembler expects it: updatePreboot and bless may move or unmount this image's
// Preboot volume. The device's real mount point decides, never the folder that was used before. The ESP follows its
// real mount point instead of being moved: a borrowed ESP mount is followed where it is, and one that has gone is
// mounted by this run (and then unmounted by it at the end).
func (a *assembler) refreshMount(ctx context.Context, key string) error {
	info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", a.devices[key])
	if err != nil {
		return err
	}
	actual := info.Str("MountPoint")
	if key == "esp" {
		if actual == "" {
			a.unmounted(key) // the borrowed mount is gone; mount() mounts the ESP itself now
			return a.mount(ctx, key)
		}
		if slices.Contains(a.mounted, key) && !a.borrowed[key] && samePath(actual, a.mounts[key]) {
			return nil // this run's own mount, still where it put it
		}
		if !samePath(actual, a.mounts[key]) {
			a.forgetRoot(key)
		}
		a.mounts[key] = actual
		a.setBorrowed(key, true)
		if !slices.Contains(a.mounted, key) {
			a.mounted = append(a.mounted, key)
		}
		return nil
	}
	if actual != "" && samePath(actual, a.mounts[key]) {
		if !slices.Contains(a.mounted, key) {
			a.mounted = append(a.mounted, key)
		}
		return nil
	}
	if actual != "" {
		if err := a.unmountVolume(ctx, key, a.devices[key]); err != nil {
			return err
		}
	}
	a.unmounted(key)
	return a.mount(ctx, key)
}

// The volumes' UUIDs in the environment of every recipe, and in WORK/uuids.env.
var uuidVariables = []struct{ key, variable string }{{"system", "SYSU"}, {"data", "DATU"}, {"preboot", "PBU"}, {"recovery", "RCU"}}

// adopt is what a resumed run does instead of layout and group-volumes: the failed run's disk, its container and volumes
// found again by their UUIDs (device numbers change across restarts), mounted as group-volumes leaves them (READONLY: the
// System read-only, as the posts mount it), and the environment the later steps read. Nothing is erased. A run that
// stopped in group-volumes itself left no uuids.env: its volumes are adopted from its record instead
// (adoptGroupVolumes), and the layer then finds them already made.
func (a *assembler) adopt(ctx context.Context, prior *Prior, readonly bool) error {
	if priorResumeLayer(prior) == "group-volumes" {
		if readonly {
			return fmt.Errorf("a run stopped in group-volumes cannot be continued after its snapshot")
		}
		return a.adoptGroupVolumes(ctx, prior)
	}
	return a.adoptFromDir(ctx, prior.Work, readonly, prior)
}

// priorResumeLayer is the first layer the failed run did not complete, or "" when it completed them all.
func priorResumeLayer(prior *Prior) string {
	done := map[string]bool{}
	for _, row := range prior.steps() {
		if complete(row) {
			done[row.Str("name")] = true
		}
	}
	for _, l := range Layers {
		if !done[l.Name] {
			return l.Name
		}
	}
	return ""
}

// containerInfoRetry is containerInfo, again after a pause while a just-attached or just-adopted container settles.
func (a *assembler) containerInfoRetry(ctx context.Context) (engine.Dict, error) {
	pause := sleep
	if a.build != nil && a.build.pause != nil {
		pause = a.build.pause
	}
	var info engine.Dict
	var err error
	for try, wait := range []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, 1 * time.Second, 0} {
		info, err = a.containerInfo(ctx)
		if err == nil {
			return info, nil
		}
		if wait == 0 || try == 3 {
			return nil, err
		}
		if perr := pause(ctx, wait); perr != nil {
			return nil, perr
		}
	}
	return info, err
}

// groupVolumeKeys are the five volumes group-volumes makes, by the role diskutil lists each with.
var groupVolumeKeys = []struct{ key, role string }{
	{"system", "System"}, {"data", "Data"}, {"preboot", "Preboot"}, {"recovery", "Recovery"}, {"vm", "VM"},
}

// groupVolumeName is the name group-volumes gives KEY's volume in a build named NAME.
func groupVolumeName(key, name string) string {
	switch key {
	case "system":
		return name
	case "data":
		return name + " - Data"
	case "preboot":
		return "Preboot"
	case "recovery":
		return "Recovery"
	case "vm":
		return "VM"
	}
	return ""
}

// classifyGroupVolumes is the container's volumes by key, when they are exactly the five group-volumes makes:
// one each of System/Data/Preboot/Recovery/VM, with the names this build gives them and a UUID each. Anything
// else — a placeholder, a partial set, another system's volumes — is refused, never adopted or written over.
func classifyGroupVolumes(listing engine.Dict, name string) (map[string]engine.Dict, error) {
	volumes := listing.List("Volumes")
	if len(volumes) != len(groupVolumeKeys) {
		return nil, fmt.Errorf("the container holds %d volumes, not the %d group-volumes makes: "+
			"not the failed run's container, refusing", len(volumes), len(groupVolumeKeys))
	}
	found := map[string]engine.Dict{}
	for _, v := range volumes {
		row := engine.AsDict(v)
		roles := row.List("Roles")
		if len(roles) != 1 {
			return nil, fmt.Errorf("volume %s has roles %v, not one of System/Data/Preboot/Recovery/VM: refusing",
				row.Str("DeviceIdentifier"), roles)
		}
		key := ""
		for _, kv := range groupVolumeKeys {
			if roles[0] == kv.role {
				key = kv.key
			}
		}
		if key == "" || found[key] != nil {
			return nil, fmt.Errorf("volume %s has role %v, duplicated or unknown: refusing",
				row.Str("DeviceIdentifier"), roles[0])
		}
		if row.Str("DeviceIdentifier") == "" || uuidOf(row) == "" {
			return nil, fmt.Errorf("the %s volume has no device or no UUID: refusing", key)
		}
		if want := groupVolumeName(key, name); row.Str("Name") != want {
			return nil, fmt.Errorf("the %s volume is named %q, not %q: not this build's volume, refusing",
				key, row.Str("Name"), want)
		}
		found[key] = row
	}
	return found, nil
}

// verifyGroupVolumes checks the container LISTING holds exactly group-volumes' five volumes, in one group:
// Data's UUID is GROUP (the recorded group_uuid; empty: Data's UUID itself), and System and Data are both in
// that group, as diskutil info reports each volume. It returns the volumes by key.
func (a *assembler) verifyGroupVolumes(ctx context.Context, listing engine.Dict, group string) (map[string]engine.Dict, error) {
	found, err := classifyGroupVolumes(listing, a.config.Name)
	if err != nil {
		return nil, err
	}
	if group == "" {
		group = uuidOf(found["data"])
	}
	if !strings.EqualFold(uuidOf(found["data"]), group) {
		return nil, fmt.Errorf("the Data volume's UUID is %s, not the recorded group %s: "+
			"not the failed run's container, refusing", uuidOf(found["data"]), group)
	}
	container := listing.Str("ContainerReference")
	for _, kv := range groupVolumeKeys {
		row := found[kv.key]
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", row.Str("DeviceIdentifier"))
		if err != nil {
			return nil, err
		}
		if info.Str("DeviceIdentifier") != row.Str("DeviceIdentifier") ||
			!strings.EqualFold(info.Str("VolumeUUID"), uuidOf(row)) ||
			info.Str("VolumeName") != row.Str("Name") ||
			(container != "" && info.Str("APFSContainerReference") != container) {
			return nil, fmt.Errorf("the %s volume %s is not as the container lists it: refusing",
				kv.key, row.Str("DeviceIdentifier"))
		}
		if kv.key == "system" || kv.key == "data" {
			if got := info.Str("APFSVolumeGroupID"); !strings.EqualFold(got, group) {
				return nil, fmt.Errorf("the %s volume is in group %q, not %q: not the failed run's volumes, refusing",
					kv.key, got, group)
			}
		}
	}
	return found, nil
}

// recordedVolumesMatch checks the failed run's recorded volumes against the ones found: every key recorded, and
// each at the same partition index it was made at (disk numbers may have changed between starts, indexes do not).
func recordedVolumesMatch(prior *Prior, found map[string]engine.Dict, esp string) error {
	recorded := prior.raw.Obj("volumes")
	if recorded == nil {
		return fmt.Errorf("the failed run recorded no volumes: refusing to adopt the container")
	}
	for _, kv := range groupVolumeKeys {
		was, now := recorded.Str(kv.key), found[kv.key].Str("DeviceIdentifier")
		if was == "" || partitionIndex(was) != partitionIndex(now) {
			return fmt.Errorf("the %s volume was recorded as %q and is %q now: not the failed run's container, refusing",
				kv.key, was, now)
		}
	}
	if was := recorded.Str("esp"); was == "" || partitionIndex(was) != partitionIndex(esp) {
		return fmt.Errorf("the ESP was recorded as %q and is %q now: refusing", was, esp)
	}
	return nil
}

// adoptGroupVolumes continues a run that stopped in group-volumes, after the five volumes were made (the ESP mount
// is where it stopped, the ESP being already mounted by the user): the record and the container must agree exactly
// — layout and golden-system complete, nothing later, the recorded target, volumes and group_uuid against the
// container's five volumes, their names, Data's UUID and the System/Data group — and only then are the volumes
// adopted and mounted as group-volumes leaves them, uuids.env rebuilt from the volumes themselves, and the
// System copy (the expensive part) kept. A container that does not agree is refused untouched.
func (a *assembler) adoptGroupVolumes(ctx context.Context, prior *Prior) error {
	done := map[string]bool{}
	for _, row := range prior.steps() {
		if complete(row) {
			done[row.Str("name")] = true
		}
	}
	if !done["layout"] || !done["golden-system"] || done["group-volumes"] {
		return fmt.Errorf("the failed run did not stop in group-volumes with layout and golden-system complete: refusing")
	}
	for _, l := range Layers[groupLayer+1:] {
		if done[l.Name] {
			return fmt.Errorf("the failed run completed %s after group-volumes: refusing to adopt its container", l.Name)
		}
	}
	group := prior.raw.Str("group_uuid")
	if group == "" {
		return fmt.Errorf("the failed run recorded no volume group: refusing to adopt the container")
	}
	if target := prior.raw.Obj("target"); target != nil && target.Str("kind") != a.target.Kind() {
		return fmt.Errorf("the failed run's target was a %s, not a %s: refusing", target.Str("kind"), a.target.Kind())
	}
	setID, err := os.ReadFile(filepath.Join(prior.Work, "set-id.json"))
	if err != nil {
		return fmt.Errorf("the failed run left no record of the System's set-ID files: %w", err)
	}
	if err := a.target.adopt(ctx, a.cmd); err != nil {
		return err
	}
	info, err := a.containerInfoRetry(ctx)
	if err != nil {
		return err
	}
	found, err := a.verifyGroupVolumes(ctx, info, group)
	if err != nil {
		return err
	}
	if err := recordedVolumesMatch(prior, found, espDevice(a.target)); err != nil {
		return err
	}
	if a.devices == nil {
		a.devices = map[string]string{}
	}
	if a.uuids == nil {
		a.uuids = map[string]string{}
	}
	if a.environment == nil {
		a.environment = map[string]string{}
	}
	clear(a.devices)
	a.deviceOrder = nil
	clear(a.uuids)
	a.container = info.Str("ContainerReference")
	for _, kv := range groupVolumeKeys {
		a.setDevice(kv.key, found[kv.key].Str("DeviceIdentifier"))
		a.uuids[kv.key] = uuidOf(found[kv.key])
	}
	a.setDevice("esp", espDevice(a.target))
	a.group = group
	for _, key := range volumeKeys {
		if err := a.mount(ctx, key); err != nil {
			return err
		}
	}
	if err := a.recordUUIDs(ctx); err != nil {
		return err
	}
	if !samePath(prior.Work, a.work) {
		if err := os.WriteFile(filepath.Join(a.work, "set-id.json"), setID, 0o644); err != nil {
			return err
		}
	}
	a.cmd.say("group-volumes resumed: the failed run's five volumes adopted as recorded; the System copy is kept")
	return nil
}

// recordUUIDs writes WORK/uuids.env from the volumes as diskutil reports them now, checked against the UUIDs they
// were made (or adopted) with, and puts them in the environment the recipes read.
func (a *assembler) recordUUIDs(ctx context.Context) error {
	if a.environment == nil {
		a.environment = map[string]string{}
	}
	text := ""
	for _, v := range uuidVariables {
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", a.devices[v.key])
		if err != nil {
			return err
		}
		uuid := info.Str("VolumeUUID")
		if uuid == "" || (a.uuids[v.key] != "" && !strings.EqualFold(uuid, a.uuids[v.key])) {
			return fmt.Errorf("the %s volume's UUID is %q now and was %q when it was made", v.key, uuid, a.uuids[v.key])
		}
		a.uuids[v.key] = uuid
		a.environment[v.variable] = uuid
		text += v.variable + "=" + shellQuote(uuid) + "\n"
	}
	a.environment["GRP"] = a.group
	text += "GRP=" + shellQuote(a.group) + "\nNAME=" + shellQuote(a.config.Name) + "\n"
	return os.WriteFile(filepath.Join(a.work, "uuids.env"), []byte(text), 0o644)
}

// adoptFromDir attaches a.target, verifies its APFS volume UUIDs against DIR/{uuids.env,set-id.json}, mounts every
// volume, and copies the volume metadata into a.work (unless DIR is already a.work). With PRIOR (a resumed run,
// not the base-image cache) the container must also agree with the failed run's record exactly, as at
// group-volumes: the five volumes with their names and roles, Data's UUID the recorded group and System/Data in
// it, the recorded partition indexes, and uuids.env naming those very volumes. A container holding another
// system's volumes — or this build's name over another group — is refused before anything is mounted.
func (a *assembler) adoptFromDir(ctx context.Context, dir string, readonly bool, prior *Prior) error {
	text, err := os.ReadFile(filepath.Join(dir, "uuids.env"))
	if err != nil {
		return fmt.Errorf("the failed run left no list of its volumes: %w", err)
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(text), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			values[k] = shellUnquote(v)
		}
	}
	setID, err := os.ReadFile(filepath.Join(dir, "set-id.json"))
	if err != nil {
		return fmt.Errorf("the failed run left no record of the System's set-ID files: %w", err)
	}
	if err := a.target.adopt(ctx, a.cmd); err != nil {
		return err
	}
	info, err := a.containerInfoRetry(ctx)
	if err != nil {
		return err
	}
	clear(a.devices)
	a.deviceOrder = nil
	clear(a.uuids)
	a.container = info.Str("ContainerReference")
	volumes := volumeIDs(info)
	for _, v := range uuidVariables {
		uuid := values[v.variable]
		device := ""
		if found, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", uuid); err == nil { // an error: no volume with that UUID on this Mac
			device = found.Str("DeviceIdentifier")
		}
		if uuid == "" || volumes[device] == nil {
			return fmt.Errorf("%s volume %s is not in the container of %s: not the failed run's disk", v.key, uuid, a.target.whole())
		}
		a.setDevice(v.key, device)
		a.uuids[v.key] = uuid
		a.environment[v.variable] = uuid
	}
	for device, row := range volumes {
		if slices.Contains(row.List("Roles"), any("VM")) {
			a.setDevice("vm", device)
		}
	}
	a.setDevice("esp", espDevice(a.target))
	a.group = values["GRP"]
	a.environment["GRP"] = a.group
	if prior != nil {
		if err := a.verifyAdopted(ctx, info, prior, values); err != nil {
			return err
		}
	}
	for _, key := range volumeKeys {
		if key == "system" && readonly {
			err = a.mountSystemReadonly(ctx)
		} else {
			err = a.mount(ctx, key)
		}
		if err != nil {
			return err
		}
	}
	if !samePath(dir, a.work) {
		if err := os.WriteFile(filepath.Join(a.work, "uuids.env"), text, 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(a.work, "set-id.json"), setID, 0o644); err != nil {
			return err
		}
		if links, err := os.ReadFile(filepath.Join(dir, firmlinksFile)); err == nil { // the firmlinks it left to the target
			if err := os.WriteFile(filepath.Join(a.work, firmlinksFile), links, 0o644); err != nil {
				return err
			}
		}
		// The kernel collections keepCollections copied out of the System as darwin27-kernel linked them: a
		// resumed run that keeps that recipe does not link them again, so the copies carry over as they are.
		for _, rel := range []string{"BootKernelExtensions.kc", "kc/BootKernelExtensions.kc",
			"kc/BootKernelExtensions.kc.elides", "kc/SystemKernelExtensions.kc"} {
			body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				continue // a run that stopped before the kernel link left none
			}
			dst := filepath.Join(a.work, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(dst, body, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyAdopted is the record half of adoptFromDir: the container INFO holds exactly the failed run's five
// volumes (verifyGroupVolumes against its recorded group), at the partition indexes it recorded them at, and
// uuids.env's VALUES name those volumes and that group. Nothing has been mounted yet when this refuses.
func (a *assembler) verifyAdopted(ctx context.Context, info engine.Dict, prior *Prior, values map[string]string) error {
	group := prior.raw.Str("group_uuid")
	if group == "" {
		return fmt.Errorf("the failed run recorded no volume group: refusing to adopt the container")
	}
	if target := prior.raw.Obj("target"); target != nil && target.Str("kind") != a.target.Kind() {
		return fmt.Errorf("the failed run's target was a %s, not a %s: refusing", target.Str("kind"), a.target.Kind())
	}
	found, err := a.verifyGroupVolumes(ctx, info, group)
	if err != nil {
		return err
	}
	if err := recordedVolumesMatch(prior, found, espDevice(a.target)); err != nil {
		return err
	}
	for _, v := range uuidVariables {
		if !strings.EqualFold(values[v.variable], uuidOf(found[v.key])) {
			return fmt.Errorf("uuids.env names the %s volume %s, not %s as recorded: refusing",
				v.key, values[v.variable], uuidOf(found[v.key]))
		}
		if a.devices[v.key] != found[v.key].Str("DeviceIdentifier") {
			return fmt.Errorf("the %s volume is %s, not %s as adopted: refusing",
				v.key, a.devices[v.key], found[v.key].Str("DeviceIdentifier"))
		}
	}
	if !strings.EqualFold(values["GRP"], group) {
		return fmt.Errorf("uuids.env names the group %s, not %s as recorded: refusing", values["GRP"], group)
	}
	if a.devices["vm"] != found["vm"].Str("DeviceIdentifier") {
		return fmt.Errorf("the vm volume is %s, not %s as adopted: refusing",
			a.devices["vm"], found["vm"].Str("DeviceIdentifier"))
	}
	return nil
}

// shellQuote is Python's shlex.quote, and shellUnquote reads it back.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '_' || r == '@' || r == '%' || r == '+' || r == '=' || r == ':' || r == ',' || r == '.' || r == '/' || r == '-' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func shellUnquote(s string) string {
	var out strings.Builder
	quote := rune(0)
	for _, r := range s {
		switch {
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		case r == quote:
			quote = 0
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// root is the volume KEY, opened for this program's own reads and writes. It is opened once after the volume was checked:
// the device has the UUID the volume got when it was made and is mounted where the assembler mounted it, and what was
// opened is on that device. No path is ever joined to the mount point and used.
func (a *assembler) root(ctx context.Context, key string) (*os.Root, error) {
	a.rootMu.Lock()
	if r := a.roots[key]; r != nil {
		a.rootMu.Unlock()
		return r, nil
	}
	mounted := slices.Contains(a.mounted, key)
	device := a.devices[key]
	mountPath := a.mounts[key]
	uuid := a.uuids[key]
	a.rootMu.Unlock()
	if !mounted {
		return nil, fmt.Errorf("the %s volume is not mounted", key)
	}
	if key != "esp" { // the ESP is the target's first partition; a FAT volume has no UUID diskutil keeps
		// what is mounted at the mount point is asked, not what the device says about itself
		info, err := a.cmd.plist(ctx, "diskutil", "info", "-plist", mountPath)
		if err != nil {
			return nil, err
		}
		if uuid == "" || !strings.EqualFold(info.Str("VolumeUUID"), uuid) || info.Str("DeviceIdentifier") != device {
			return nil, fmt.Errorf("%s is not the %s volume this build made: %s with UUID %q is mounted there, not %s with %q",
				mountPath, key, info.Str("DeviceIdentifier"), info.Str("VolumeUUID"), device, uuid)
		}
		if at := info.Str("MountPoint"); at == "" || !samePath(at, mountPath) {
			return nil, fmt.Errorf("the %s volume is mounted at %q, not where this build mounted it", key, at)
		}
	}
	r, err := a.build.enter(mountPath, strings.TrimPrefix(device, "/dev/"))
	if err != nil {
		return nil, err
	}
	a.rootMu.Lock()
	if existing := a.roots[key]; existing != nil {
		a.rootMu.Unlock()
		r.Close()
		return existing, nil
	}
	a.roots[key] = r
	a.rootMu.Unlock()
	return r, nil
}

// enterVolume opens MOUNT, and asks what was opened which device it is on: another volume can take a path at any time.
func enterVolume(mount, device string) (*os.Root, error) {
	r, err := os.OpenRoot(mount)
	if err != nil {
		return nil, err
	}
	top, err := r.Open(".")
	if err != nil {
		r.Close()
		return nil, err
	}
	defer top.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(top.Fd()), &fs); err != nil {
		r.Close()
		return nil, err
	}
	real, err := filepath.EvalSymlinks(mount)
	if err != nil {
		real = mount
	}
	from, on := unix.ByteSliceToString(fs.Mntfromname[:]), unix.ByteSliceToString(fs.Mntonname[:])
	if from != "/dev/"+device || (on != mount && on != real) {
		r.Close()
		return nil, fmt.Errorf("%s is mounted at %s, where this build mounted %s", from, on, device)
	}
	return r, nil
}
