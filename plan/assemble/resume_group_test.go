package assemble

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lythka/hao/core/pyjson"
)

// The ESP as the user keeps it (automounted at /Volumes/EFI) and a group-volumes that stopped at mounting it:
// the mount is borrowed, never unmounted here, and the five volumes already made are adopted from the record.

// espFake is diskutil for one ESP partition, /dev/disk0s2, mounted wherever mountPoint says.
type espFake struct {
	mountPoint string
	calls      []string
}

func (f *espFake) Run(_ context.Context, c Call) ([]byte, error) {
	j := strings.Join(c.Argv, " ")
	f.calls = append(f.calls, j)
	switch {
	case j == "diskutil info -plist /dev/disk0s2":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk0s2", "VolumeName": "EFI",
			"Content": "Microsoft Basic Data", "FilesystemType": "msdos", "MountPoint": f.mountPoint}), nil
	case c.Argv[0] == "/sbin/mount_msdos":
		f.mountPoint = c.Argv[len(c.Argv)-1]
	case has(c.Argv, "diskutil", "mount"):
		f.mountPoint = after(c.Argv, "-mountPoint")
	case has(c.Argv, "diskutil", "unmount"):
		f.mountPoint = ""
	default:
		return nil, fmt.Errorf("unexpected command %q", j)
	}
	return nil, nil
}

func espAssembler(t *testing.T, fake *espFake, darwin int) *assembler {
	t.Helper()
	work := t.TempDir()
	home := filepath.Join(work, "mnt", "esp")
	cmd := toolsFor(fake)
	cmd.say = func(string) {}
	return &assembler{
		build: &Build{darwin: darwin, pause: func(context.Context, time.Duration) error { return nil },
			enter: func(mount, _ string) (*os.Root, error) { return os.OpenRoot(mount) }},
		target:    &containerTarget{},
		cmd:       cmd,
		work:      work,
		mounts:    map[string]string{"esp": home},
		mountHome: map[string]string{"esp": home},
		borrowed:  map[string]bool{},
		devices:   map[string]string{"esp": "/dev/disk0s2"},
		uuids:     map[string]string{},
		roots:     map[string]*os.Root{},
	}
}

func TestESPAlreadyMountedIsBorrowedAndNeverUnmounted(t *testing.T) {
	efi := filepath.Join(t.TempDir(), "EFI")
	must(t, os.MkdirAll(efi, 0o755))
	fake := &espFake{mountPoint: efi}
	a := espAssembler(t, fake, 25)
	ctx := context.Background()

	must(t, a.mount(ctx, "esp"))
	if a.mounts["esp"] != efi || !a.borrowed["esp"] || !slices.Contains(a.mounted, "esp") {
		t.Fatalf("borrowed mount: mounts %q borrowed %v mounted %v", a.mounts["esp"], a.borrowed, a.mounted)
	}
	for _, call := range fake.calls {
		if strings.Contains(call, "mount_msdos") || strings.HasPrefix(call, "diskutil mount ") {
			t.Fatalf("an already-mounted ESP was mounted again: %q", call)
		}
	}
	// unmountVolume only forgets a borrowed mount.
	must(t, a.unmountVolume(ctx, "esp", a.mounts["esp"]))
	if fake.mountPoint != efi || slices.Contains(a.mounted, "esp") {
		t.Fatalf("borrowed ESP unmounted: mountPoint %q mounted %v", fake.mountPoint, a.mounted)
	}
	// Borrowed again, then followed where the user moves it, without unmounting.
	must(t, a.mount(ctx, "esp"))
	moved := filepath.Join(t.TempDir(), "EFI-1")
	must(t, os.MkdirAll(moved, 0o755))
	fake.mountPoint = moved
	must(t, a.refreshMount(ctx, "esp"))
	if a.mounts["esp"] != moved || !a.borrowed["esp"] {
		t.Fatalf("refresh did not follow the borrowed mount: %q borrowed %v", a.mounts["esp"], a.borrowed)
	}
	// The borrowed mount gone: this run mounts the ESP itself, at its own mount point.
	fake.mountPoint = ""
	must(t, a.refreshMount(ctx, "esp"))
	if a.borrowed["esp"] || a.mounts["esp"] != a.mountHome["esp"] || fake.mountPoint != a.mountHome["esp"] {
		t.Fatalf("own mount after the borrowed one went: mounts %q borrowed %v at %q",
			a.mounts["esp"], a.borrowed, fake.mountPoint)
	}
	// And close unmounts the mount this run made itself.
	if errs := a.close(ctx); len(errs) != 0 {
		t.Fatalf("close: %v", errs)
	}
	if fake.mountPoint != "" {
		t.Fatalf("own ESP mount left mounted at %q", fake.mountPoint)
	}
	unmounts := 0
	for _, call := range fake.calls {
		if strings.HasPrefix(call, "diskutil unmount ") {
			unmounts++
			if call != "diskutil unmount "+a.mountHome["esp"] {
				t.Fatalf("unmounted %q, only this run's own mount may be unmounted", call)
			}
		}
	}
	if unmounts != 1 {
		t.Fatalf("unmounts %d, want 1 (calls %v)", unmounts, fake.calls)
	}
}

func TestESPUnmountedIsMountedAndUnmountedByThisRun(t *testing.T) {
	for _, darwin := range []int{25, 27} {
		fake := &espFake{}
		a := espAssembler(t, fake, darwin)
		ctx := context.Background()
		must(t, a.mount(ctx, "esp"))
		if a.borrowed["esp"] || fake.mountPoint != a.mountHome["esp"] {
			t.Fatalf("darwin %d: borrowed %v at %q", darwin, a.borrowed, fake.mountPoint)
		}
		// Mounting again finds this run's own mount and keeps it its own.
		must(t, a.mount(ctx, "esp"))
		must(t, a.refreshMount(ctx, "esp"))
		if a.borrowed["esp"] {
			t.Fatalf("darwin %d: own mount taken for a borrowed one", darwin)
		}
		mounts := 0
		for _, call := range fake.calls {
			if strings.Contains(call, "mount_msdos") || strings.HasPrefix(call, "diskutil mount ") {
				mounts++
			}
		}
		if mounts != 1 {
			t.Fatalf("darwin %d: mounted %d times (%v)", darwin, mounts, fake.calls)
		}
		if errs := a.close(ctx); len(errs) != 0 || fake.mountPoint != "" {
			t.Fatalf("darwin %d: close errs %v, ESP still at %q", darwin, errs, fake.mountPoint)
		}
	}
}

// groupFake is the container beside Tahoe after group-volumes made its five volumes and stopped at the ESP:
// target container disk5 (store disk0s3), Tahoe disk2, the ESP disk0s2 already mounted.
type groupFake struct {
	efi     string
	volumes []map[string]any // the target container's volumes, as apfs list rows
	groups  map[string]string
	mounts  map[string]string // device -> mount point
	calls   []string
}

func newGroupFake(efi string) *groupFake {
	return &groupFake{
		efi: efi,
		volumes: []map[string]any{
			{"DeviceIdentifier": "disk5s2", "Name": "macOS", "Roles": []any{"System"}, "APFSVolumeUUID": "SYSTEM-UUID"},
			{"DeviceIdentifier": "disk5s1", "Name": "macOS - Data", "Roles": []any{"Data"}, "APFSVolumeUUID": "DATA-UUID"},
			{"DeviceIdentifier": "disk5s3", "Name": "Preboot", "Roles": []any{"Preboot"}, "APFSVolumeUUID": "PREBOOT-UUID"},
			{"DeviceIdentifier": "disk5s4", "Name": "Recovery", "Roles": []any{"Recovery"}, "APFSVolumeUUID": "RECOVERY-UUID"},
			{"DeviceIdentifier": "disk5s5", "Name": "VM", "Roles": []any{"VM"}, "APFSVolumeUUID": "VM-UUID"},
		},
		groups: map[string]string{"disk5s2": "DATA-UUID", "disk5s1": "DATA-UUID"},
		mounts: map[string]string{},
	}
}

func (f *groupFake) rows() []any {
	rows := make([]any, len(f.volumes))
	for i, v := range f.volumes {
		rows[i] = v
	}
	return rows
}

func (f *groupFake) Run(_ context.Context, c Call) ([]byte, error) {
	j := strings.Join(c.Argv, " ")
	f.calls = append(f.calls, j)
	switch {
	case j == "diskutil apfs list -plist":
		return plistBytes(map[string]any{"Containers": []any{
			map[string]any{"ContainerReference": "disk2",
				"PhysicalStores": []any{map[string]any{"DeviceIdentifier": "disk0s4"}},
				"Volumes": []any{map[string]any{"DeviceIdentifier": "disk2s4", "Roles": []any{"System"}},
					map[string]any{"DeviceIdentifier": "disk2s1", "Roles": []any{"Data"}}}},
			map[string]any{"ContainerReference": "disk5",
				"PhysicalStores": []any{map[string]any{"DeviceIdentifier": "disk0s3"}},
				"Volumes":        f.rows()},
		}}), nil
	case j == "diskutil info -plist /":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk2s4s1", "APFSContainerReference": "disk2"}), nil
	case j == "diskutil info -plist disk0s2" || j == "diskutil info -plist /dev/disk0s2":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk0s2", "VolumeName": "EFI",
			"Content": "Microsoft Basic Data", "FilesystemType": "msdos", "MountPoint": f.efi}), nil
	case j == "diskutil info -plist disk5":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk5", "TotalSize": int64(86) << 30}), nil
	case len(c.Argv) > 1 && c.Argv[0] == "df":
		text := "Filesystem 512-blocks Used Available Capacity Mounted on\n"
		for _, p := range c.Argv[2:] {
			text += fmt.Sprintf("/dev/disk2s1 1 1 1 1%% %s\n", p)
		}
		return []byte(text), nil
	case has(c.Argv, "diskutil", "info", "-plist"):
		device := c.Argv[3]
		for _, v := range f.volumes {
			if v["DeviceIdentifier"] == device || v["APFSVolumeUUID"] == device {
				device = v["DeviceIdentifier"].(string)
				row := map[string]any{"DeviceIdentifier": device, "VolumeName": v["Name"],
					"VolumeUUID": v["APFSVolumeUUID"], "APFSContainerReference": "disk5",
					"MountPoint": f.mounts[device]}
				if g := f.groups[device]; g != "" {
					row["APFSVolumeGroupID"] = g
				}
				return plistBytes(row), nil
			}
		}
		return nil, fmt.Errorf("no such volume %s", device)
	case has(c.Argv, "diskutil", "mount"):
		f.mounts[c.Argv[len(c.Argv)-1]] = after(c.Argv, "-mountPoint")
	case has(c.Argv, "diskutil", "enableOwnership"):
	case has(c.Argv, "diskutil", "unmount"):
		what := c.Argv[len(c.Argv)-1]
		for device, point := range f.mounts {
			if what == device || what == point {
				delete(f.mounts, device)
			}
		}
	default:
		return nil, fmt.Errorf("unexpected command %q", j)
	}
	return nil, nil
}

func groupConfig(t *testing.T, work string) *Config {
	t.Helper()
	c, err := ParseConfig([]byte(`{"work": "` + work + `", "size_bytes": 85899345920, "name": "macOS",
		"python": "/staged/python", "payload": "/staged/golden-payload", "kernel": "/staged/kernel",
		"kdk": "/staged/kdk", "fl": "/staged/fl", "esp": "/local/esp", "donor_tool": "/staged/tahoe-donors/make",
		"donors": {"native": "/local/native"},
		"container": "disk5", "confirm_container": "disk5", "esp_partition": "disk0s2"}`))
	must(t, err)
	return c
}

// groupPrior is the failed run's record: layout and golden-system complete, group-volumes stopped at the ESP,
// the volumes recorded under the container's old number disk1 (it is disk5 now).
func groupPrior(t *testing.T, dir string) *Prior {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "set-id.json"), []byte(`[]`), 0o644))
	steps := []any{
		pyjson.New().Set("name", "layout").Set("complete", true),
		pyjson.New().Set("name", "golden-system").Set("complete", true),
		pyjson.New().Set("name", "group-volumes"),
	}
	raw := pyjson.New().Set("status", "failed").Set("steps", steps).
		Set("group_uuid", "DATA-UUID").
		Set("volumes", pyjson.New().
			Set("system", "disk1s2").Set("data", "disk1s1").Set("preboot", "disk1s3").
			Set("recovery", "disk1s4").Set("vm", "disk1s5").Set("esp", "/dev/disk0s2")).
		Set("target", pyjson.New().Set("kind", "container").Set("container", "/dev/disk1").
			Set("esp", "/dev/disk0s2").Set("accepted", true))
	return &Prior{Work: dir, raw: raw}
}

func groupAssembler(t *testing.T, fake *groupFake) *assembler {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	must(t, os.MkdirAll(work, 0o755))
	config := groupConfig(t, work)
	target, err := targetFor(config)
	must(t, err)
	cmd := toolsFor(fake)
	cmd.say = func(string) {}
	a := &assembler{
		build: &Build{darwin: 25, pause: func(context.Context, time.Duration) error { return nil },
			enter: func(mount, _ string) (*os.Root, error) { return os.OpenRoot(mount) }},
		config: config, target: target, cmd: cmd, work: work,
		mounts: map[string]string{}, mountHome: map[string]string{}, borrowed: map[string]bool{},
		devices: map[string]string{}, uuids: map[string]string{}, roots: map[string]*os.Root{},
		environment: map[string]string{},
	}
	for _, k := range volumeKeys {
		a.mounts[k] = filepath.Join(work, "mnt", k)
		a.mountHome[k] = a.mounts[k]
	}
	return a
}

func TestGroupVolumesResumeAdoptsTheFiveVolumes(t *testing.T) {
	efi := filepath.Join(t.TempDir(), "EFI")
	must(t, os.MkdirAll(efi, 0o755))
	fake := newGroupFake(efi)
	a := groupAssembler(t, fake)
	prior := groupPrior(t, filepath.Join(t.TempDir(), "prior"))
	ctx := context.Background()

	must(t, a.adopt(ctx, prior, false))
	if a.group != "DATA-UUID" || a.devices["system"] != "disk5s2" || a.devices["data"] != "disk5s1" ||
		a.devices["esp"] != "/dev/disk0s2" || a.uuids["system"] != "SYSTEM-UUID" {
		t.Fatalf("adopted group %q devices %v uuids %v", a.group, a.devices, a.uuids)
	}
	if a.mounts["esp"] != efi || !a.borrowed["esp"] {
		t.Fatalf("ESP not borrowed at %q: mounts %q borrowed %v", efi, a.mounts["esp"], a.borrowed)
	}
	uuids, err := os.ReadFile(filepath.Join(a.work, "uuids.env"))
	must(t, err)
	for _, want := range []string{"SYSU=SYSTEM-UUID", "DATU=DATA-UUID", "PBU=PREBOOT-UUID",
		"RCU=RECOVERY-UUID", "GRP=DATA-UUID", "NAME=macOS"} {
		if !strings.Contains(string(uuids), want+"\n") {
			t.Fatalf("uuids.env missing %q:\n%s", want, uuids)
		}
	}
	if _, err := os.Stat(filepath.Join(a.work, "set-id.json")); err != nil {
		t.Fatalf("set-id.json not carried over: %v", err)
	}
	// The layer itself then finds the volumes already made and makes nothing again.
	must(t, a.groupVolumes(ctx, nil))
	for _, call := range fake.calls {
		for _, bad := range []string{"addVolume", "deleteVolume", "partitionDisk", "unmount " + efi} {
			if strings.Contains(call, bad) {
				t.Fatalf("resume issued %q", call)
			}
		}
	}
	// Close unmounts this run's mounts and leaves the borrowed ESP mounted.
	if errs := a.close(ctx); len(errs) != 0 {
		t.Fatalf("close: %v", errs)
	}
	if len(fake.mounts) != 0 {
		t.Fatalf("volumes left mounted: %v", fake.mounts)
	}
	for _, call := range fake.calls {
		if strings.HasPrefix(call, "diskutil unmount") && strings.Contains(call, efi) {
			t.Fatalf("borrowed ESP unmounted at close: %q", call)
		}
	}
}

func TestGroupVolumesResumeRefusesWhatDoesNotAgree(t *testing.T) {
	cases := []struct {
		name  string
		why   string
		fake  func(*groupFake)
		prior func(*Prior)
	}{
		{name: "another group recorded", why: "not the recorded group",
			prior: func(p *Prior) { p.raw.Set("group_uuid", "OTHER-UUID") }},
		{name: "no group recorded", why: "recorded no volume group",
			prior: func(p *Prior) { p.raw.Set("group_uuid", nil) }},
		{name: "system in another group", why: "in group",
			fake: func(f *groupFake) { f.groups["disk5s2"] = "OTHER-UUID" }},
		{name: "data in no group", why: "in group",
			fake: func(f *groupFake) { delete(f.groups, "disk5s1") }},
		{name: "another system's name", why: "not this build's volume",
			fake: func(f *groupFake) { f.volumes[0]["Name"] = "Golden Gate" }},
		{name: "a volume missing", why: "holds 4 volumes",
			fake: func(f *groupFake) { f.volumes = f.volumes[:4] }},
		{name: "a sixth volume", why: "holds 6 volumes",
			fake: func(f *groupFake) {
				f.volumes = append(f.volumes, map[string]any{"DeviceIdentifier": "disk5s6",
					"Name": "Extra", "Roles": []any{}, "APFSVolumeUUID": "EXTRA-UUID"})
			}},
		{name: "a duplicated role", why: "duplicated or unknown",
			fake: func(f *groupFake) { f.volumes[4]["Roles"] = []any{"Recovery"} }},
		{name: "recorded at another index", why: "was recorded as",
			prior: func(p *Prior) { p.raw.Obj("volumes").Set("system", "disk1s9") }},
		{name: "no volumes recorded", why: "recorded no volumes",
			prior: func(p *Prior) { p.raw.Del("volumes") }},
		{name: "another target kind", why: "target was a disk",
			prior: func(p *Prior) { p.raw.Obj("target").Set("kind", "disk") }},
		{name: "golden-system incomplete", why: "did not stop in group-volumes",
			prior: func(p *Prior) {
				p.raw.Set("steps", []any{
					pyjson.New().Set("name", "layout").Set("complete", true),
					pyjson.New().Set("name", "golden-system"),
				})
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			efi := filepath.Join(t.TempDir(), "EFI")
			must(t, os.MkdirAll(efi, 0o755))
			fake := newGroupFake(efi)
			if tc.fake != nil {
				tc.fake(fake)
			}
			a := groupAssembler(t, fake)
			prior := groupPrior(t, filepath.Join(t.TempDir(), "prior"))
			if tc.prior != nil {
				tc.prior(prior)
			}
			err := a.adoptGroupVolumes(context.Background(), prior)
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err %v, want %q", err, tc.why)
			}
			for _, call := range fake.calls {
				if strings.HasPrefix(call, "diskutil mount ") || strings.Contains(call, "addVolume") ||
					strings.Contains(call, "deleteVolume") || strings.HasPrefix(call, "diskutil unmount") {
					t.Fatalf("a refused container saw %q", call)
				}
			}
			if _, err := os.Stat(filepath.Join(a.work, "uuids.env")); !os.IsNotExist(err) {
				t.Fatalf("uuids.env written for a refused container: %v", err)
			}
		})
	}
}

// A container target's disk numbers may change between starts: container, its confirmation and the ESP's disk
// are not compared, but the ESP's partition index and the target kind are.
func TestResumePointContainerRenumbering(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	config := groupConfig(t, work) // container disk5, ESP disk0s2
	priorConfig := groupConfig(t, filepath.Join(t.TempDir(), "work")).
		with("container", "disk1").with("confirm_container", "disk1").with("esp_partition", "disk9s2")
	steps := []any{
		pyjson.New().Set("name", "layout").Set("complete", true),
		pyjson.New().Set("name", "golden-system").Set("complete", true),
		pyjson.New().Set("name", "group-volumes"),
	}
	prior := &Prior{Work: priorConfig.Work, raw: pyjson.New().Set("status", "failed").
		Set("configuration", priorConfig.raw).Set("steps", steps)}
	// The configurations differ only below their LOCAL folders and in the renumbered names: make every other
	// path the same by pointing the prior's work at the same LOCAL shape.
	prior.raw.Obj("configuration").Set("work", filepath.Join(filepath.Dir(work), "work"))
	at, err := ResumePoint(config, prior, false)
	if err != nil || Layers[at].Name != "group-volumes" {
		t.Fatalf("renumbered container: at %v err %v", at, err)
	}
	prior.raw.Obj("configuration").Set("esp_partition", "disk9s1")
	if _, err := ResumePoint(config, prior, false); err == nil ||
		!strings.Contains(err.Error(), "ESP partition differs") {
		t.Fatalf("another ESP partition: %v", err)
	}
	prior.raw.Obj("configuration").Set("esp_partition", "disk9s2").Set("container", "").
		Set("confirm_container", "").Set("image", "/local/target.img")
	if _, err := ResumePoint(config, prior, false); err == nil ||
		!strings.Contains(err.Error(), "target was image") {
		t.Fatalf("another target kind: %v", err)
	}
}

// recipesPrior is the failed run beside Tahoe that stopped in recipes (golden-gate-userspace): every layer
// through hardware complete, the kernel recipe complete, uuids.env written, the kernel collections copied out.
func recipesPrior(t *testing.T, dir string) *Prior {
	t.Helper()
	prior := groupPrior(t, dir)
	steps := []any{}
	for _, name := range []string{"layout", "golden-system", "group-volumes", "golden-finalize", "boot-and-esp", "hardware"} {
		steps = append(steps, pyjson.New().Set("name", name).Set("complete", true))
	}
	steps = append(steps,
		pyjson.New().Set("name", "recipes"),
		pyjson.New().Set("name", "recipe darwin27-kernel").Set("complete", true),
		pyjson.New().Set("name", "recipe golden-gate-userspace"))
	prior.raw.Set("steps", steps)
	uuids := "SYSU=SYSTEM-UUID\nDATU=DATA-UUID\nPBU=PREBOOT-UUID\nRCU=RECOVERY-UUID\nGRP=DATA-UUID\nNAME=macOS\n"
	must(t, os.WriteFile(filepath.Join(dir, "uuids.env"), []byte(uuids), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "kc"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "BootKernelExtensions.kc"), []byte("boot kc"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "kc", "SystemKernelExtensions.kc"), []byte("system kc"), 0o644))
	return prior
}

// A run that stopped in recipes adopts the same five volumes through uuids.env, verified against the record
// exactly as at group-volumes, and carries the kernel collections out with it.
func TestRecipesResumeAdoptsTheFiveVolumes(t *testing.T) {
	efi := filepath.Join(t.TempDir(), "EFI")
	must(t, os.MkdirAll(efi, 0o755))
	fake := newGroupFake(efi)
	a := groupAssembler(t, fake)
	prior := recipesPrior(t, filepath.Join(t.TempDir(), "prior"))
	must(t, a.adopt(context.Background(), prior, false))
	if a.group != "DATA-UUID" || a.devices["system"] != "disk5s2" || a.devices["data"] != "disk5s1" ||
		a.devices["vm"] != "disk5s5" || a.uuids["system"] != "SYSTEM-UUID" ||
		a.environment["GRP"] != "DATA-UUID" {
		t.Fatalf("adopted group %q devices %v uuids %v env %v", a.group, a.devices, a.uuids, a.environment)
	}
	if a.mounts["esp"] != efi || !a.borrowed["esp"] {
		t.Fatalf("ESP not borrowed at %q: mounts %q borrowed %v", efi, a.mounts["esp"], a.borrowed)
	}
	for rel, want := range map[string]string{
		"BootKernelExtensions.kc": "boot kc", "kc/SystemKernelExtensions.kc": "system kc",
	} {
		body, err := os.ReadFile(filepath.Join(a.work, filepath.FromSlash(rel)))
		must(t, err)
		if string(body) != want {
			t.Fatalf("%s carried over as %q, want %q", rel, body, want)
		}
	}
	for _, call := range fake.calls {
		for _, bad := range []string{"addVolume", "deleteVolume", "partitionDisk", "unmount " + efi} {
			if strings.Contains(call, bad) {
				t.Fatalf("resume issued %q", call)
			}
		}
	}
	if errs := a.close(context.Background()); len(errs) != 0 {
		t.Fatalf("close: %v", errs)
	}
	if len(fake.mounts) != 0 {
		t.Fatalf("volumes left mounted: %v", fake.mounts)
	}
}

// What does not agree with the record is refused before anything is mounted: another system's volumes under
// this build's names, a sixth volume, uuids.env naming another group.
func TestRecipesResumeRefusesWhatDoesNotAgree(t *testing.T) {
	cases := []struct {
		name  string
		why   string
		fake  func(*groupFake)
		prior func(t *testing.T, dir string, p *Prior)
	}{
		{name: "system in another group", why: "in group",
			fake: func(f *groupFake) { f.groups["disk5s2"] = "OTHER-UUID" }},
		{name: "another system's name", why: "not this build's volume",
			fake: func(f *groupFake) { f.volumes[0]["Name"] = "Golden Gate" }},
		{name: "a sixth volume", why: "holds 6 volumes",
			fake: func(f *groupFake) {
				f.volumes = append(f.volumes, map[string]any{"DeviceIdentifier": "disk5s6",
					"Name": "Extra", "Roles": []any{}, "APFSVolumeUUID": "EXTRA-UUID"})
			}},
		{name: "uuids.env names another group", why: "uuids.env names the group",
			prior: func(t *testing.T, dir string, p *Prior) {
				uuids := "SYSU=SYSTEM-UUID\nDATU=DATA-UUID\nPBU=PREBOOT-UUID\nRCU=RECOVERY-UUID\nGRP=OTHER-UUID\nNAME=macOS\n"
				must(t, os.WriteFile(filepath.Join(dir, "uuids.env"), []byte(uuids), 0o644))
			}},
		{name: "recorded at another index", why: "was recorded as",
			prior: func(t *testing.T, dir string, p *Prior) { p.raw.Obj("volumes").Set("data", "disk1s9") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			efi := filepath.Join(t.TempDir(), "EFI")
			must(t, os.MkdirAll(efi, 0o755))
			fake := newGroupFake(efi)
			if tc.fake != nil {
				tc.fake(fake)
			}
			a := groupAssembler(t, fake)
			dir := filepath.Join(t.TempDir(), "prior")
			prior := recipesPrior(t, dir)
			if tc.prior != nil {
				tc.prior(t, dir, prior)
			}
			err := a.adopt(context.Background(), prior, false)
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err %v, want %q", err, tc.why)
			}
			for _, call := range fake.calls {
				if strings.HasPrefix(call, "diskutil mount ") || strings.Contains(call, "addVolume") ||
					strings.Contains(call, "deleteVolume") || strings.HasPrefix(call, "diskutil unmount") {
					t.Fatalf("a refused container saw %q", call)
				}
			}
		})
	}
}
