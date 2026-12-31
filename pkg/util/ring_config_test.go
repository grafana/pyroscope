package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTrimIPv6Brackets(t *testing.T) {
	for _, tt := range []struct {
		name, addr, want string
	}{
		{name: "empty", addr: "", want: ""},
		{name: "IPv4", addr: "10.0.0.1", want: "10.0.0.1"},
		{name: "hostname", addr: "pyroscope-0.pyroscope", want: "pyroscope-0.pyroscope"},
		{name: "IPv6", addr: "2001:db8::1", want: "2001:db8::1"},
		{name: "bracketed IPv6", addr: "[2001:db8::1]", want: "2001:db8::1"},
		{name: "bracketed IPv6 with trailing colons", addr: "[2001:db8:1:2:3::]", want: "2001:db8:1:2:3::"},
		{name: "bracketed IPv6 with zone", addr: "[fe80::1%eth0]", want: "fe80::1%eth0"},
		{name: "bracketed IPv4", addr: "[10.0.0.1]", want: "[10.0.0.1]"},
		{name: "bracketed hostname", addr: "[pyroscope-0]", want: "[pyroscope-0]"},
		{name: "unbalanced brackets", addr: "[2001:db8::1", want: "[2001:db8::1"},
		{name: "with port", addr: "[2001:db8::1]:4040", want: "[2001:db8::1]:4040"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, TrimIPv6Brackets(tt.addr))
		})
	}
}
