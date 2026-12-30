package assemble

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lythka/hao/core/pyjson"
)

// The container target: a dedicated APFS container beside the running system (disk0: s1 ESP, s2 Tahoe's store
// with container disk1, s3 the Golden Gate container's store with container disk5 and one placeholder volume).
// Nothing of Tahoe's is erased, partitioned or unmounted.

type containerFake struct {
	runningContainer string
	volumes          []any // disk5's volumes
	espContent       string
	espFS            string
	containerSize    int64
	dfDevice         string
	calls            []string
}

func newContainerFake() *containerFake {
	return &containerFake{
		runningContainer: "disk1",
		volumes:          []any{map[string]any{"DeviceIdentifier": "disk5s1", "Roles": []any{}}},
		espContent:       "EFI",
		espFS:            "msdos",
		containerSize:    80 << 30,
		dfDevice:         "/dev/disk1s5",
	}
}

func (f *containerFake) Run(_ context.Context, c Call) ([]byte, error) {
	j := strings.Join(c.Argv, " ")
	f.calls = append(f.calls, j)
	switch {
	case j == "diskutil apfs list -plist":
		return plistBytes(map[string]any{"Containers": []any{
			map[string]any{"ContainerReference": "disk1",
				"PhysicalStores": []any{map[string]any{"DeviceIdentifier": "disk0s2"}},
				"Volumes": []any{map[string]any{"DeviceIdentifier": "disk1s1", "Roles": []any{"System"}},
					map[string]any{"DeviceIdentifier": "disk1s5", "Roles": []any{"Data"}}}},
			map[string]any{"ContainerReference": "disk5",
				"PhysicalStores": []any{map[string]any{"DeviceIdentifier": "disk0s3"}},
				"Volumes":        f.volumes},
		}}), nil
	case j == "diskutil apfs list -plist disk5" || j == "diskutil apfs list -plist disk1":
		ref, store := "disk5", "disk0s3"
		if strings.HasSuffix(j, "disk1") {
			ref, store = "disk1", "disk0s2"
		}
		return plistBytes(map[string]any{"Containers": []any{
			map[string]any{"ContainerReference": ref,
				"PhysicalStores": []any{map[string]any{"DeviceIdentifier": store}},
				"Volumes":        f.volumes}}}), nil
	case j == "diskutil info -plist /":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk1s1s1",
			"APFSContainerReference": f.runningContainer}), nil
	case j == "diskutil info -plist disk0s1":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk0s1", "Content": f.espContent,
			"FilesystemType": f.espFS}), nil
	case j == "diskutil info -plist disk5":
		return plistBytes(map[string]any{"DeviceIdentifier": "disk5", "TotalSize": f.containerSize}), nil
	case len(c.Argv) > 1 && c.Argv[0] == "df":
		text := "Filesystem 512-blocks Used Available Capacity Mounted on\n"
		for _, p := range c.Argv[2:] {
			text += fmt.Sprintf("%s 1 1 1 1%% %s\n", f.dfDevice, p)
		}
		return []byte(text), nil
	case strings.HasPrefix(j, "diskutil unmount "):
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %q", j)
}

func containerConfig(t *testing.T) *Config {
	t.Helper()
	c, err := ParseConfig([]byte(`{"work": "/local/work", "size_bytes": 64424509440, "name": "Golden Gate",
		"python": "/staged/python", "payload": "/staged/golden-payload", "kernel": "/staged/kernel",
		"kdk": "/staged/kdk", "fl": "/staged/fl", "esp": "/local/esp", "donor_tool": "/staged/tahoe-donors/make",
		"donors": {"native": "/local/native"},
		"container": "disk5", "confirm_container": "disk5", "esp_partition": "disk0s1"}`))
	must(t, err)
	return c
}

func TestAnEligibleContainerBesideTahoeIsAccepted(t *testing.T) {
	target, err := targetFor(containerConfig(t))
	must(t, err)
	fake := newContainerFake()
	must(t, target.prepare(context.Background(), toolsFor(fake)))
	if target.Kind() != "container" || target.whole() != "/dev/disk0" ||
		target.binding() != "apfs-container:disk5" || !target.keepESP() {
		t.Fatalf("kind %q whole %q binding %q keepESP %v", target.Kind(), target.whole(), target.binding(), target.keepESP())
	}
	if espDevice(target) != "/dev/disk0s1" || storeOf(target) != "disk0s3" {
		t.Fatalf("esp %q store %q", espDevice(target), storeOf(target))
	}
	// Only the placeholder was unmounted: no partitionDisk, no unmountDisk, nothing of Tahoe's.
	var writes []string
	for _, c := range fake.calls {
		if !strings.HasPrefix(c, "diskutil info") && !strings.HasPrefix(c, "diskutil apfs list") &&
			!strings.HasPrefix(c, "df ") {
			writes = append(writes, c)
		}
	}
	if !slices.Equal(writes, []string{"diskutil unmount disk5s1"}) {
		t.Fatalf("writes: %v", writes)
	}
	if got := string(pyjson.Dumps(target.record(), -1, false)); got !=
		`{"kind": "container", "container": "/dev/disk5", "esp": "/dev/disk0s1", "minimum_bytes": 64424509440, "accepted": true}` {
		t.Fatalf("record: %s", got)
	}
	// partition is a no-op.
	before := len(fake.calls)
	must(t, target.partition(context.Background(), toolsFor(fake), "Golden Gate"))
	if len(fake.calls) != before {
		t.Fatalf("partition issued %v", fake.calls[before:])
	}
}

func TestEveryRefusalOfTheContainerTarget(t *testing.T) {
	cases := []struct {
		name   string
		why    string
		config func(*Config) *Config
		fake   func(*containerFake)
	}{
		{name: "unconfirmed", why: "not confirmed: confirm_container must be disk5",
			config: func(c *Config) *Config { return c.with("confirm_container", "") }},
		{name: "another name typed", why: "not confirmed",
			config: func(c *Config) *Config { return c.with("confirm_container", "disk6") }},
		{name: "the running container", why: "holds the running system",
			fake: func(f *containerFake) { f.runningContainer = "disk5" }},
		{name: "an OS already there", why: "already holds an OS volume (System)",
			fake: func(f *containerFake) {
				f.volumes = []any{map[string]any{"DeviceIdentifier": "disk5s1", "Roles": []any{"System"}}}
			}},
		{name: "not empty", why: "exactly one placeholder volume, holds 2",
			fake: func(f *containerFake) {
				f.volumes = append(f.volumes, map[string]any{"DeviceIdentifier": "disk5s2", "Roles": []any{}})
			}},
		{name: "too small", why: "too small",
			fake: func(f *containerFake) { f.containerSize = 30 << 30 }},
		{name: "work inside the target", why: "work folder",
			fake: func(f *containerFake) { f.dfDevice = "/dev/disk5s1" }},
		{name: "ESP is no EFI partition", why: "not an EFI/FAT partition",
			fake: func(f *containerFake) { f.espContent = "Apple_APFS"; f.espFS = "apfs" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := containerConfig(t)
			if tc.config != nil {
				c = tc.config(c)
			}
			target, err := targetFor(c)
			must(t, err)
			fake := newContainerFake()
			if tc.fake != nil {
				tc.fake(fake)
			}
			err = target.prepare(context.Background(), toolsFor(fake))
			if err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err %v, want %q", err, tc.why)
			}
			for _, call := range fake.calls {
				if strings.HasPrefix(call, "diskutil unmount") || strings.Contains(call, "partitionDisk") {
					t.Fatalf("a refused container saw %q", call)
				}
			}
		})
	}
}

func TestContainerBindingRefusesOtherAndRunningContainers(t *testing.T) {
	target, err := targetFor(containerConfig(t))
	must(t, err)
	fake := newContainerFake()
	must(t, target.prepare(context.Background(), toolsFor(fake)))
	a := &assembler{target: target, cmd: toolsFor(fake)}
	listing, err := a.boundContainer(context.Background(), "disk5")
	must(t, err)
	if listing.Str("ContainerReference") != "disk5" {
		t.Fatalf("listing %v", listing)
	}
	if _, err := a.boundContainer(context.Background(), "disk1"); err == nil ||
		!strings.Contains(err.Error(), "does not match") {
		t.Fatalf("other container: %v", err)
	}
	fake.runningContainer = "disk5"
	if _, err := a.boundContainer(context.Background(), "disk5"); err == nil ||
		!strings.Contains(err.Error(), "running system") {
		t.Fatalf("running container: %v", err)
	}
}

func TestContainerRendering(t *testing.T) {
	kit := &Kit{Dir: "/kit", config: pyjson.New().
		Set("work", "${LOCAL}/work").Set("name", "Golden Gate").Set("size_bytes", int64(1)).
		// a legacy kit may still name the image it was staged for; the rendering replaces it
		Set("image", "${LOCAL}/target.img")}
	c, err := kit.Render(Rendering{Local: "/local", Container: "disk5",
		ConfirmContainer: "disk5", ESPPartition: "disk0s1"})
	must(t, err)
	if c.Container != "disk5" || c.ESPPartition != "disk0s1" || c.Image != "" || c.Disk != "" {
		t.Fatalf("rendered %+v", c)
	}
	if _, err := kit.Render(Rendering{Local: "/local", Container: "disk5"}); err == nil {
		t.Fatal("unconfirmed container rendered")
	}
	if _, err := kit.Render(Rendering{Local: "/local", Container: "disk5", ConfirmContainer: "disk5",
		ESPPartition: "disk0s1", Disk: "disk0", ConfirmDisk: "disk0"}); err == nil {
		t.Fatal("container+disk rendered")
	}
}

// alreadyUnmountFake answers every unmount as diskutil does for a volume that is not mounted (the real
// failure: a container target's prepare unmounted the placeholder, then the layout step asked again).
type alreadyUnmountFake struct{ calls int }

func (f *alreadyUnmountFake) Run(_ context.Context, c Call) ([]byte, error) {
	f.calls++
	return nil, fmt.Errorf("%s: exit status 1: disk5s1 was already unmounted", strings.Join(c.Argv, " "))
}

func TestAlreadyUnmountedIsSuccess(t *testing.T) {
	if alreadyUnmounted(nil) || alreadyUnmounted(fmt.Errorf("diskutil unmount disk5s1: exit status 1: dissented by mds")) {
		t.Fatal("a refusal was taken for already-unmounted")
	}
	fake := &alreadyUnmountFake{}
	a := &assembler{cmd: toolsFor(fake)}
	must(t, a.unmount(context.Background(), "disk5s1"))
	must(t, a.unmountClean(context.Background(), "disk5s1"))
	if fake.calls != 2 { // one attempt each: no retries, no force
		t.Fatalf("calls %d, want 2", fake.calls)
	}
}
