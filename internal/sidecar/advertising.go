package sidecar

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
)

// Advertisement is the public side-car contract carried by discovery.
type Advertisement struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Path         string   `json:"path"`
	Methods      []string `json:"methods"`
	Auth         string   `json:"auth"`
	PriceSats    *int64   `json:"price_sats,omitempty"`
	Pricing      string   `json:"pricing,omitempty"`
	MaxPriceSats int64    `json:"max_price_sats,omitempty"`
}

func (r *Registry) Advertisements(healthyOnly bool) []Advertisement {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []Advertisement
	for _, svc := range r.services {
		entry := svc.entry
		if !entry.Advertise || (healthyOnly && !svc.status.Healthy) {
			continue
		}
		ad := Advertisement{Name: entry.Name, Description: entry.Description, Path: "/svc/" + entry.Name + "/",
			Methods: slices.Clone(entry.Methods), Auth: entry.Auth}
		if entry.Pricing == PricingSidecar {
			ad.Pricing, ad.MaxPriceSats = "dynamic", entry.MaxPriceSats
		} else {
			ad.PriceSats = &entry.PriceSats
		}
		result = append(result, ad)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// DecodeAdvertisements keeps malformed service data from discarding the rest
// of a peer heartbeat. Re-serialization uses only the public contract.
func DecodeAdvertisements(raw json.RawMessage) []Advertisement {
	var items [maxEntries][]byte
	count, ok := boundedArray(raw, items[:])
	if !ok {
		return nil
	}
	var result []Advertisement
	seen := make(map[string]bool, count)
	for _, item := range items[:count] {
		var fields struct {
			Methods advertisementMethods `json:"methods"`
		}
		if json.Unmarshal(item, &fields) != nil || fields.Methods.invalid {
			continue
		}
		var ad Advertisement
		if json.Unmarshal(item, &ad) != nil || seen[ad.Name] || !ad.valid() {
			continue
		}
		seen[ad.Name] = true
		result = append(result, ad)
	}
	return result
}

func (ad Advertisement) valid() bool {
	if ad.Path != "/svc/"+ad.Name+"/" {
		return false
	}
	entry := DefaultEntry(ad.Name, "http://127.0.0.1:1")
	entry.Description, entry.Methods, entry.Auth = ad.Description, ad.Methods, ad.Auth
	entry.MaxPriceSats = ad.MaxPriceSats
	switch {
	case ad.Pricing == "dynamic" && ad.PriceSats == nil:
		entry.Pricing = PricingSidecar
	case ad.Pricing == "" && ad.PriceSats != nil:
		entry.PriceSats = *ad.PriceSats
	default:
		return false
	}
	return entry.validate() == nil
}

// AdvertisementList decodes the extension without retaining the peer's raw JSON.
type AdvertisementList []Advertisement

func (list *AdvertisementList) UnmarshalJSON(data []byte) error {
	if *list != nil {
		*list = AdvertisementList{}
		return nil
	}
	*list = DecodeAdvertisements(data)
	if *list == nil {
		*list = AdvertisementList{}
	}
	return nil
}

const maxAdvertisementBytes = 16 << 10

type advertisementMethods struct{ invalid bool }

func (m *advertisementMethods) UnmarshalJSON(data []byte) error {
	var methods [5][]byte
	_, ok := boundedArray(data, methods[:])
	m.invalid = m.invalid || !ok
	return nil
}

// boundedArray records slices of valid JSON without allocating an array or
// copying elements. Nested values and quoted commas do not count as elements.
func boundedArray(data []byte, elements [][]byte) (int, bool) {
	if len(data) > maxAdvertisementBytes || !json.Valid(data) {
		return 0, false
	}
	data = bytes.TrimSpace(data)
	if data[0] != '[' {
		return 0, false
	}
	data = bytes.TrimSpace(data[1 : len(data)-1])
	if len(data) == 0 {
		return 0, true
	}
	start, depth, count := 0, 0, 0
	quoted := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if quoted {
			switch c {
			case '\\':
				i++
			case '"':
				quoted = false
			}
			continue
		}
		switch c {
		case '"':
			quoted = true
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if depth == 0 {
				if count == len(elements)-1 {
					return 0, false
				}
				elements[count] = data[start:i]
				count++
				start = i + 1
			}
		}
	}
	elements[count] = data[start:]
	return count + 1, true
}
