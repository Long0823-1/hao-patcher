package kit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lythka/hao/core/work"
)

// A staged codeid_carrier row is verified at staging: either build.json form, hashes recorded and matching.
func TestCheckCodeIDCarrier(t *testing.T) {
	dir := t.TempDir()
	carrier, archive := []byte("carrier object"), []byte("archive")
	if err := os.WriteFile(filepath.Join(dir, "carrier.o"), carrier, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "libhao_codeid.a"), archive, 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(record any) {
		data, _ := json.Marshal(record)
		if err := os.WriteFile(filepath.Join(dir, "build.json"), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(map[string]any{"carrier_o": work.SHA256(carrier),
		"hao_runtime": map[string]any{"libhao_codeid_a": work.SHA256(archive)}})
	if err := checkCodeIDCarrier(dir); err != nil {
		t.Fatal("producer form:", err)
	}
	write(map[string]any{"target": "codeid", "outputs": map[string]any{
		"carrier.o": work.SHA256(carrier), "libhao_codeid.a": work.SHA256(archive)}})
	if err := checkCodeIDCarrier(dir); err != nil {
		t.Fatal("outputs form:", err)
	}
	for name, record := range map[string]any{
		"no hashes":        map[string]any{},
		"one hash missing": map[string]any{"outputs": map[string]any{"carrier.o": work.SHA256(carrier)}},
		"wrong hash": map[string]any{"outputs": map[string]any{
			"carrier.o": work.SHA256(archive), "libhao_codeid.a": work.SHA256(archive)}},
		"forms disagree": map[string]any{"carrier_o": work.SHA256(archive),
			"hao_runtime": map[string]any{"libhao_codeid_a": work.SHA256(archive)},
			"outputs":     map[string]any{"carrier.o": work.SHA256(carrier), "libhao_codeid.a": work.SHA256(archive)}},
	} {
		write(record)
		if err := checkCodeIDCarrier(dir); err == nil || !strings.Contains(err.Error(), "codeid_carrier") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := os.Remove(filepath.Join(dir, "build.json")); err != nil {
		t.Fatal(err)
	}
	if err := checkCodeIDCarrier(dir); err == nil {
		t.Fatal("accepted a carrier row with no build.json")
	}
}
