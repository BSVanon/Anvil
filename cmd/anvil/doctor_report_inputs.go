package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func doctorAutomaticResults(cfg *config.Config) []doctor.Result {
	now := time.Now().UTC()
	_, reason, err := updatepolicy.ReadDaemonDesired(cfg.Node.DataDir, now)
	desired := doctor.Result{ID: "automatic_update.desired_state", Status: doctor.StatusOK}
	switch reason {
	case updatepolicy.ReasonValid:
	case updatepolicy.ReasonMissing:
		desired.Status, desired.Code = doctor.StatusSkipped, doctor.CodeNotConfigured
	case updatepolicy.ReasonUnsafe, updatepolicy.ReasonInvalid:
		desired.Status = doctor.StatusFail
	default:
		desired.Status, desired.Code = doctor.StatusSkipped, doctor.CodeUnavailable
	}
	if err != nil && reason == updatepolicy.ReasonValid {
		desired.Status, desired.Code = doctor.StatusSkipped, doctor.CodeUnavailable
	}
	trusted := doctor.Result{ID: "automatic_update.trusted_key", Status: doctor.StatusOK}
	keys, keyErr := anvilrelease.TrustedKeys()
	if keyErr != nil || len(keys) == 0 {
		trusted.Status = doctor.StatusFail
	}
	return []doctor.Result{desired, trusted}
}

func reportPaymentDiscovery(ctx context.Context, endpoint string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	response, err := (&http.Client{Timeout: 2 * time.Second}).Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	var discovery struct {
		Endpoints []struct {
			Price int `json:"price"`
		} `json:"endpoints"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&discovery) != nil {
		return false
	}
	for _, route := range discovery.Endpoints {
		if route.Price > 0 {
			return true
		}
	}
	return false
}

func doctorKnownSecrets(cfg *config.Config) []string {
	secrets := make([]string, 0, 8)
	collectDoctorSecrets(reflect.ValueOf(cfg), "", false, &secrets)
	return secrets
}

func collectDoctorSecrets(value reflect.Value, path string, secretPath bool, secrets *[]string) {
	if !value.IsValid() {
		return
	}
	for value.Kind() == reflect.Pointer || value.Kind() == reflect.Interface {
		if value.IsNil() {
			return
		}
		value = value.Elem()
	}
	switch value.Kind() {
	case reflect.Struct:
		typeOf := value.Type()
		for i := 0; i < value.NumField(); i++ {
			field := typeOf.Field(i)
			name := strings.Split(field.Tag.Get("toml"), ",")[0]
			if name == "" || name == "-" {
				name = field.Name
			}
			childPath := name
			if path != "" {
				childPath = path + "." + name
			}
			collectDoctorSecrets(value.Field(i), childPath, secretPath || doctorSecretName(name), secrets)
		}
	case reflect.Map:
		iterator := value.MapRange()
		for iterator.Next() {
			name, ok := iterator.Key().Interface().(string)
			if !ok {
				continue
			}
			collectDoctorSecrets(iterator.Value(), path+"."+name, secretPath || doctorSecretName(name), secrets)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			collectDoctorSecrets(value.Index(i), path, secretPath, secrets)
		}
	case reflect.String:
		if secretPath && value.String() != "" {
			*secrets = append(*secrets, value.String())
		}
	}
}

func doctorSecretName(name string) bool {
	lower := strings.ToLower(name)
	for _, marker := range []string{"wif", "token", "key", "secret", "password", "credential"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
