package kit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lythka/hao/core/work"
)

// checkCodeIDCarrier verifies a staged codeid_carrier row before the kit is published: its build.json must record
// both objects' hashes, in either form a producer writes (intel/shims/codeid/codeid's {carrier_o,
// hao_runtime:{libhao_codeid_a}}, or release/build's generic {outputs:{carrier.o, libhao_codeid.a}} — a locally
// built kit), the two forms must agree when both are present, and the objects beside it must hash to the recorded
// values. The assembly checks the same again when it links the carrier (producers/runtime/identity), but a kit
// whose carrier record the assembly would refuse must fail here, at staging, not hours into a build.
func checkCodeIDCarrier(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "build.json"))
	if err != nil {
		return fmt.Errorf("codeid_carrier: build.json cannot be read: %w", err)
	}
	var record struct {
		Carrier string `json:"carrier_o"`
		Runtime struct {
			Archive string `json:"libhao_codeid_a"`
		} `json:"hao_runtime"`
		Outputs map[string]string `json:"outputs"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return fmt.Errorf("codeid_carrier: build.json cannot be read: %w", err)
	}
	hashes := map[string]string{"carrier.o": record.Carrier, "libhao_codeid.a": record.Runtime.Archive}
	for name, want := range hashes {
		if got := record.Outputs[name]; got != "" {
			if want != "" && want != got {
				return fmt.Errorf("codeid_carrier: build.json records two different hashes for %s", name)
			}
			hashes[name] = got
		}
	}
	for _, name := range []string{"carrier.o", "libhao_codeid.a"} {
		want := hashes[name]
		if want == "" {
			return fmt.Errorf("codeid_carrier: build.json does not record the hash of %s", name)
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("codeid_carrier: %s cannot be read: %w", name, err)
		}
		if work.SHA256(body) != want {
			return fmt.Errorf("codeid_carrier: %s is not the %s its build.json records", name, name)
		}
	}
	return nil
}
