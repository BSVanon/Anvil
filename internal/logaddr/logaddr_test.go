package logaddr

import "testing"

func TestDefaultLogsNoAddress(t *testing.T) {
	SetMode(Off)
	if v := Value("203.0.113.77:5555"); v != "" {
		t.Fatalf("default mode logged %q", v)
	}
	if a := Args("remote_addr", "203.0.113.77:5555"); a != nil {
		t.Fatalf("default mode produced args %v", a)
	}
	if Current() != Off {
		t.Fatal("zero mode is not off")
	}
}

func TestFormat(t *testing.T) {
	cases := []struct {
		m    Mode
		in   string
		want string
	}{
		{Prefix, "203.0.113.77:5555", "203.0.113.0/24"},
		{Prefix, "203.0.113.77", "203.0.113.0/24"},
		{Prefix, "[2001:db8:1234:5678:9abc:def0:1111:2222]:443", "2001:db8:1234::/48"},
		{Prefix, "2001:db8:1234:5678::1", "2001:db8:1234::/48"},
		{Prefix, "::ffff:198.51.100.9", "198.51.100.0/24"},
		{Prefix, "fe80::1%eth0", "fe80::/48"},
		{Prefix, "203.0.113.77, 2001:db8:1234::1,junk", "203.0.113.0/24, 2001:db8:1234::/48"},
		{Prefix, "not-an-ip", ""},
		{Prefix, "", ""},
		{Full, "203.0.113.77:5555", "203.0.113.77:5555"},
		{Off, "203.0.113.77", ""},
	}
	for _, c := range cases {
		if got := Format(c.m, c.in); got != c.want {
			t.Errorf("Format(%v,%q)=%q want %q", c.m, c.in, got, c.want)
		}
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Mode{"": Off, "off": Off, "Prefix": Prefix, " full ": Full} {
		if m, err := Parse(in); err != nil || m != want {
			t.Errorf("Parse(%q)=%v,%v", in, m, err)
		}
	}
	if _, err := Parse("everything"); err == nil {
		t.Fatal("bad value accepted")
	}
}

func TestArgsFollowMode(t *testing.T) {
	defer SetMode(Off)
	SetMode(Prefix)
	a := Args("remote_addr", "198.51.100.9:1")
	if len(a) != 2 || a[0] != "remote_addr" || a[1] != "198.51.100.0/24" {
		t.Fatalf("args=%v", a)
	}
}

func TestURLHost(t *testing.T) {
	before := Current()
	t.Cleanup(func() { SetMode(before) })
	const withDetails = "wss://user:password@203.0.113.77:5555/seed?key=private#frag"
	for _, tc := range []struct {
		mode Mode
		url  string
		want string
	}{
		{Off, withDetails, ""},
		{Prefix, withDetails, "203.0.113.0/24"},
		{Full, withDetails, "203.0.113.77:5555"},
		{Full, "ws://[2001:db8::1]:5555/seed", "[2001:db8::1]:5555"},
		{Full, "wss://seed.example/seed", "seed.example"},
		{Prefix, "wss://seed.example/seed", ""},
		{Full, "wss://seed.example:invalid/seed", ""},
		{Full, "/seed?key=private", ""},
	} {
		SetMode(tc.mode)
		if got := URLHost(tc.url); got != tc.want {
			t.Errorf("URLHost in %s mode for %q = %q, want %q", tc.mode, tc.url, got, tc.want)
		}
	}
}
