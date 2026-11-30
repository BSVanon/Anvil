package config

import (
	"fmt"
	"math"
	"strings"
)

const (
	defaultClassRatePerSec = 5
	defaultClassRateBurst  = 50
)

// MeshClassConfig groups receive-only peers under one operator-defined label.
type MeshClassConfig struct {
	Name          string   `toml:"name"`
	Peers         []string `toml:"peers"`
	ReceiveTopics []string `toml:"receive_topics"`
	RatePerSec    float64  `toml:"rate_per_sec"`
	RateBurst     int      `toml:"rate_burst"`
}

// UnmarshalTOML makes class tables strict even though the legacy top-level
// decoder intentionally tolerates unknown keys elsewhere for compatibility.
func (c *MeshClassConfig) UnmarshalTOML(data interface{}) error {
	table, ok := data.(map[string]interface{})
	if !ok {
		return fmt.Errorf("mesh.classes entry must be a table")
	}
	for key := range table {
		switch key {
		case "name", "peers", "receive_topics", "rate_per_sec", "rate_burst":
		default:
			return fmt.Errorf("mesh.classes: unknown key %q", key)
		}
	}
	var err error
	if c.Name, err = classString(table, "name"); err != nil {
		return err
	}
	if c.Peers, err = classStrings(table, "peers"); err != nil {
		return err
	}
	if c.ReceiveTopics, err = classStrings(table, "receive_topics"); err != nil {
		return err
	}
	if c.RatePerSec, err = classFloat(table, "rate_per_sec"); err != nil {
		return err
	}
	if c.RateBurst, err = classInt(table, "rate_burst"); err != nil {
		return err
	}
	return nil
}

func classString(table map[string]interface{}, key string) (string, error) {
	value, exists := table[key]
	if !exists {
		return "", nil
	}
	result, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("mesh.classes.%s must be a string", key)
	}
	return result, nil
}

func classStrings(table map[string]interface{}, key string) ([]string, error) {
	value, exists := table[key]
	if !exists {
		return nil, nil
	}
	values, ok := value.([]map[string]interface{})
	if ok && len(values) == 0 {
		return nil, nil
	}
	raw, ok := value.([]interface{})
	if !ok {
		return nil, fmt.Errorf("mesh.classes.%s must be an array of strings", key)
	}
	result := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("mesh.classes.%s must be an array of strings", key)
		}
		result = append(result, text)
	}
	return result, nil
}

func classFloat(table map[string]interface{}, key string) (float64, error) {
	value, exists := table[key]
	if !exists {
		return 0, nil
	}
	switch number := value.(type) {
	case float64:
		return number, nil
	case int64:
		return float64(number), nil
	default:
		return 0, fmt.Errorf("mesh.classes.%s must be a number", key)
	}
}

func classInt(table map[string]interface{}, key string) (int, error) {
	value, exists := table[key]
	if !exists {
		return 0, nil
	}
	number, ok := value.(int64)
	if !ok {
		return 0, fmt.Errorf("mesh.classes.%s must be an integer", key)
	}
	return int(number), nil
}

// ParseMeshClassPeer separates a class peer identity from its optional dial URL.
func ParseMeshClassPeer(value string) (identity, endpoint string, err error) {
	parts := strings.SplitN(strings.TrimSpace(value), "@", 2)
	identity = strings.ToLower(strings.TrimSpace(parts[0]))
	if !isCompressedPubKeyHex(identity) {
		return "", "", fmt.Errorf("%q is not a valid compressed public key in hex", value)
	}
	if len(parts) == 1 {
		return identity, "", nil
	}
	endpoint = strings.TrimSpace(parts[1])
	if !strings.HasPrefix(endpoint, "wss://") {
		return "", "", fmt.Errorf("%q must use a wss:// dial URL", value)
	}
	if err := validateMeshAdvertiseURL(endpoint); err != nil {
		return "", "", fmt.Errorf("%q has an invalid dial URL: %w", value, err)
	}
	return identity, endpoint, nil
}

func finalizeMeshClasses(mesh *MeshConfig) error {
	allowed := make(map[string]struct{}, len(mesh.AllowedPeers))
	for _, peer := range mesh.AllowedPeers {
		allowed[strings.ToLower(strings.TrimSpace(peer))] = struct{}{}
	}
	seenNames := make(map[string]struct{}, len(mesh.Classes))
	seenPeers := make(map[string]string)
	for i := range mesh.Classes {
		class := &mesh.Classes[i]
		class.Name = strings.TrimSpace(class.Name)
		if class.Name == "" {
			return fmt.Errorf("mesh.classes[%d].name must not be empty", i)
		}
		if _, exists := seenNames[class.Name]; exists {
			return fmt.Errorf("mesh.classes: duplicate name %q", class.Name)
		}
		seenNames[class.Name] = struct{}{}
		if len(class.Peers) == 0 {
			return fmt.Errorf("mesh.classes[%d].peers must not be empty", i)
		}
		if len(class.ReceiveTopics) == 0 {
			return fmt.Errorf("mesh.classes[%d].receive_topics must not be empty", i)
		}
		for topicIndex, topic := range class.ReceiveTopics {
			if strings.TrimSpace(topic) == "" {
				return fmt.Errorf("mesh.classes[%d].receive_topics[%d] must not be empty", i, topicIndex)
			}
		}
		for _, value := range class.Peers {
			identity, _, err := ParseMeshClassPeer(value)
			if err != nil {
				return fmt.Errorf("mesh.classes[%d].peers: %w", i, err)
			}
			if _, exists := allowed[identity]; exists {
				return fmt.Errorf("mesh class peer %q is also in mesh.allowed_peers", identity)
			}
			if prior, exists := seenPeers[identity]; exists {
				return fmt.Errorf("mesh class peer %q is in both %q and %q", identity, prior, class.Name)
			}
			seenPeers[identity] = class.Name
		}
		if math.IsNaN(class.RatePerSec) || math.IsInf(class.RatePerSec, 0) {
			return fmt.Errorf("mesh.classes[%d].rate_per_sec must be finite", i)
		}
		if class.RatePerSec < 0 {
			return fmt.Errorf("mesh.classes[%d].rate_per_sec must not be negative", i)
		}
		if class.RateBurst < 0 {
			return fmt.Errorf("mesh.classes[%d].rate_burst must not be negative", i)
		}
		if class.RatePerSec == 0 {
			class.RatePerSec = defaultClassRatePerSec
		}
		if class.RateBurst == 0 {
			class.RateBurst = defaultClassRateBurst
		}
	}
	return nil
}
