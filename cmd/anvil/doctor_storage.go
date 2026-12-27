package main

import (
	"encoding/json"
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/storage"
)

// doctorStorageChecks prints the Storage section from the same structured
// results /admin/doctor returns. Storage findings are warnings. A node with
// storage disabled is still asked: it keeps its store open, draining, while
// files it was paid for remain unexpired.
func doctorStorageChecks(cfg *config.Config, apiAvailable bool) int {
	if !apiAvailable {
		if cfg.Storage.Enabled {
			skip("storage: API not answering")
		} else {
			skip("storage: off")
		}
		return 0
	}
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/doctor", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(endpoint, cfg.API.AuthToken)
	if response == nil {
		if cfg.Storage.Enabled {
			skip("storage: operator doctor report unavailable")
		} else {
			skip("storage: off")
		}
		return 0
	}
	structured, _ := response["results"].([]interface{})
	results := make([]doctor.Result, 0, 4)
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) == nil && result.Section == "storage" {
			results = append(results, result)
		}
	}
	if len(results) == 0 && !cfg.Storage.Enabled {
		skip("storage: off")
		return 0
	}
	printStorageDoctorResults(results, storageAdvertisesFiles(cfg))
	return 0
}

// printStorageDoctorResults prints the storage rows. listing is whether the
// node advertises its files (storageAdvertisesFiles): only then does it pay
// an advert for each file and renewal.
func printStorageDoctorResults(results []doctor.Result, listing bool) {
	for _, result := range results {
		switch result.ID {
		case "storage.cap_exceeds_disk":
			switch result.Status {
			case doctor.StatusWarn:
				warn("storage cap %s is more than this disk can hold (%s free plus stored); uploads stop at the floor first",
					doctorStorageBytes(result.Fields["max_bytes"]), doctorStorageBytes(result.Fields["limit_bytes"]))
			case doctor.StatusOK:
				pass("storage cap %s fits the disk", doctorStorageBytes(result.Fields["max_bytes"]))
			default:
				skip("storage cap: not checked")
			}
		case "storage.floor_reached":
			switch result.Status {
			case doctor.StatusWarn:
				warn("free disk %s is at or under the storage floor %s: every upload is refused",
					doctorStorageBytes(result.Fields["free_bytes"]), doctorStorageBytes(result.Fields["floor_bytes"]))
			case doctor.StatusOK:
				pass("free disk %s is above the storage floor %s",
					doctorStorageBytes(result.Fields["free_bytes"]), doctorStorageBytes(result.Fields["floor_bytes"]))
			default:
				skip("storage floor: not checked")
			}
		case "storage.public_url_missing":
			switch result.Status {
			case doctor.StatusWarn:
				warn("storage needs an HTTPS node.public_url before uploads can be offered")
			case doctor.StatusOK:
				pass("storage public HTTPS URL is configured")
			default:
				skip("storage public URL: not checked")
			}
		case "storage.blocklist":
			switch result.Status {
			case doctor.StatusFail:
				fail("storage hash blocklist is unreadable or corrupt; uploads and pulls are refused")
			case doctor.StatusOK:
				pass("storage hash blocklist loaded")
			default:
				skip("storage hash blocklist: not checked")
			}
		case "storage.draining":
			access := ""
			if mode, ok := result.Fields["allow"].(string); ok {
				access = ", write access " + mode
			}
			files, _ := result.Fields["files"].(float64)
			reason, _ := result.Fields["reason"].(string)
			lastExpiry := storageTime(result.Fields["last_expiry"])
			switch {
			case result.Status != doctor.StatusOK:
				skip("storage draining: not checked")
			case reason == "setting":
				pass("storage is draining (storage.draining = true): no new files or renewals; %.0f files served until the last expires at %s%s", files, lastExpiry, access)
			case reason == "disabled_with_files":
				pass("storage is draining (storage.enabled = false with files still owed): %.0f files served until the last expires at %s%s", files, lastExpiry, access)
			default:
				pass("storage is selling (storage.draining = false): %.0f files stored%s", files, access)
			}
		case "storage.price_zero":
			price, _ := result.Fields["price_per_gb_month_sats"].(float64)
			switch {
			case result.Status == doctor.StatusOK && price == 0 && listing:
				pass("storage price is 0 sats per GB-month: admitted callers upload and renew free and this node pays each advertisement (the operator's subsidy)")
			case result.Status == doctor.StatusOK && price == 0:
				pass("storage price is 0 sats per GB-month: admitted callers upload and renew free (the operator's subsidy); this node does not list its files, so it pays no advertisement")
			case result.Status == doctor.StatusOK && listing:
				pass("storage price is %.0f sats per GB-month, never under the advertisement fee", price)
			case result.Status == doctor.StatusOK:
				pass("storage price is %.0f sats per GB-month, never under the advertisement fee floor; this node does not list its files, so it pays no advertisement (the floor still covers one if listing is turned on)", price)
			default:
				skip("storage price: not checked")
			}
		}
	}
}

func doctorStorageBytes(raw any) string {
	switch n := raw.(type) {
	case float64:
		return storage.FormatBytes(int64(n))
	case int64:
		return storage.FormatBytes(n)
	case int:
		return storage.FormatBytes(int64(n))
	}
	return "unknown"
}
