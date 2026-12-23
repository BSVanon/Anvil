package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// GoodNeighbourConfig limits outbound work that can burden another node.
type GoodNeighbourConfig struct {
	AdvertMintsPerDay     int `toml:"advert_mints_per_day"`
	SendsPerHostPerMinute int `toml:"sends_per_host_per_minute"`
	RefusalAlertPercent   int `toml:"refusal_alert_percent"`
}

// MonitorConfig controls an optional external heartbeat. URLs are secrets and
// are redacted by the settings API.
type MonitorConfig struct {
	PingURL        string `toml:"ping_url"`
	FailURL        string `toml:"fail_url"`
	PingInterval   string `toml:"ping_interval"`
	DiskFloorBytes int64  `toml:"disk_floor_bytes"`
}

func (m MonitorConfig) PingIntervalDuration() time.Duration {
	d, _ := time.ParseDuration(m.PingInterval)
	return d
}

func finalizeGoodNeighbour(c *Config) error {
	if c.GoodNeighbour.AdvertMintsPerDay < 0 {
		return fmt.Errorf("good_neighbour.advert_mints_per_day must not be negative")
	}
	if c.GoodNeighbour.SendsPerHostPerMinute < 0 {
		return fmt.Errorf("good_neighbour.sends_per_host_per_minute must not be negative")
	}
	if c.GoodNeighbour.RefusalAlertPercent < 0 || c.GoodNeighbour.RefusalAlertPercent > 100 {
		return fmt.Errorf("good_neighbour.refusal_alert_percent must be between 0 and 100")
	}
	if c.Log.RepeatLimitPerMinute < 0 {
		return fmt.Errorf("log.repeat_limit_per_minute must not be negative")
	}
	if c.Monitor.DiskFloorBytes < 0 {
		return fmt.Errorf("monitor.disk_floor_bytes must not be negative")
	}
	if c.GoodNeighbour.AdvertMintsPerDay <= 0 {
		c.GoodNeighbour.AdvertMintsPerDay = 200
	}
	if c.GoodNeighbour.SendsPerHostPerMinute <= 0 {
		c.GoodNeighbour.SendsPerHostPerMinute = 300
	}
	if c.Log.RepeatLimitPerMinute <= 0 {
		c.Log.RepeatLimitPerMinute = 20
	}
	if c.Monitor.PingInterval == "" {
		c.Monitor.PingInterval = "10m"
	}
	interval, err := time.ParseDuration(c.Monitor.PingInterval)
	if err != nil {
		return fmt.Errorf("monitor.ping_interval: %w", err)
	}
	if interval < time.Minute {
		return fmt.Errorf("monitor.ping_interval must be at least 1m")
	}
	if c.Monitor.DiskFloorBytes <= 0 {
		c.Monitor.DiskFloorBytes = 1 << 30
	}
	if strings.TrimSpace(c.Monitor.PingURL) == "" {
		c.Monitor.PingURL = ""
	} else if err := validMonitorURL(c.Monitor.PingURL); err != nil {
		return fmt.Errorf("monitor.ping_url: %w", err)
	}
	if strings.TrimSpace(c.Monitor.FailURL) == "" {
		c.Monitor.FailURL = ""
	} else if err := validMonitorURL(c.Monitor.FailURL); err != nil {
		return fmt.Errorf("monitor.fail_url: %w", err)
	}
	finalizeAlertLabel(c)
	return finalizeOps(&c.Ops) // the [ops] alert keys sit beside [monitor]; parse.go is at its size cap
}

func validMonitorURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("must be an absolute http or https URL")
	}
	return nil
}
