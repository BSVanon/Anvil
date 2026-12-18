package sidecar

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestSignatureCanonicalFieldsAndTampering(t *testing.T) {
	const secret = "3333333333333333333333333333333333333333333333333333333333333333"
	now := time.Unix(1700000000, 0)
	fields := Fields{
		Method: "POST", Path: "/a%2Fb", RawQuery: "q=%2F",
		Caller:    Caller{IdentityKey: "identity", SatoshisPaid: 12, Accepted: true, Txid: "txid"},
		RequestID: "id", Timestamp: now.Unix(), BodySHA256: sha256.Sum256([]byte("abc")),
	}
	wantCanonical := "POST\n/a%2Fb\nq=%2F\nidentity\n12\ntrue\ntxid\nid\n1700000000\nba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(wantCanonical))
	signature := Sign(secret, fields)
	if want := "v1=" + hex.EncodeToString(mac.Sum(nil)); signature != want {
		t.Fatalf("signature = %q, want %q", signature, want)
	}
	if !Verify(secret, fields, signature, now, 0) {
		t.Fatal("valid signature rejected")
	}
	for name, tamper := range map[string]func(*Fields){
		"method":     func(f *Fields) { f.Method = "PUT" },
		"path":       func(f *Fields) { f.Path = "/a/b" },
		"query":      func(f *Fields) { f.RawQuery = "q=/" },
		"identity":   func(f *Fields) { f.IdentityKey = "other" },
		"satoshis":   func(f *Fields) { f.SatoshisPaid++ },
		"accepted":   func(f *Fields) { f.Accepted = false },
		"txid":       func(f *Fields) { f.Txid = "other" },
		"request ID": func(f *Fields) { f.RequestID = "other" },
		"timestamp":  func(f *Fields) { f.Timestamp++ },
		"body":       func(f *Fields) { f.BodySHA256[0]++ },
	} {
		t.Run(name, func(t *testing.T) {
			changed := fields
			tamper(&changed)
			if Verify(secret, changed, signature, now, 0) {
				t.Fatal("tampered field accepted")
			}
		})
	}
	for _, skew := range []time.Duration{-61, -60, 60, 61} {
		if Verify(secret, fields, signature, now.Add(skew*time.Second), 0) != (skew >= -60 && skew <= 60) {
			t.Errorf("unexpected default verification at skew %ds", skew)
		}
	}
	if Verify(secret, fields, signature, now.Add(2*time.Second), time.Second) ||
		Verify("wrong", fields, signature, now, 0) ||
		Verify(secret, fields, "v2="+strings.TrimPrefix(signature, "v1="), now, 0) ||
		Verify(secret, fields, strings.ToUpper(signature), now, 0) {
		t.Fatal("accepted wrong secret, version, skew or casing")
	}
}

func TestSignatureRefusesLineBreaksInEveryTextField(t *testing.T) {
	const secret = "secret"
	now := time.Now()
	for name, field := range map[string]func(*Fields) *string{
		"method":     func(f *Fields) *string { return &f.Method },
		"path":       func(f *Fields) *string { return &f.Path },
		"query":      func(f *Fields) *string { return &f.RawQuery },
		"identity":   func(f *Fields) *string { return &f.IdentityKey },
		"txid":       func(f *Fields) *string { return &f.Txid },
		"request ID": func(f *Fields) *string { return &f.RequestID },
	} {
		t.Run(name, func(t *testing.T) {
			for _, lineBreak := range []string{"\n", "\r"} {
				fields := Fields{Timestamp: now.Unix()}
				*field(&fields) = "left" + lineBreak + "right"
				if Sign(secret, fields) != "" {
					t.Fatal("signed a field with a line break")
				}
				mac := hmac.New(sha256.New, []byte(secret))
				_, _ = mac.Write([]byte(fields.canonical()))
				if Verify(secret, fields, "v1="+hex.EncodeToString(mac.Sum(nil)), now, 0) {
					t.Fatal("verified a field with a line break")
				}
			}
		})
	}
}
