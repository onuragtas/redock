package api_gateway

import "testing"

func TestClientIPAllowed(t *testing.T) {
	cases := []struct {
		list []string
		ip   string
		want bool
	}{
		{nil, "203.0.113.7", true},
		{[]string{"203.0.113.7"}, "203.0.113.7", true},
		{[]string{"203.0.113.7"}, "203.0.113.8", false},
		{[]string{"198.51.100.0/24"}, "198.51.100.99", true},
		{[]string{"198.51.100.0/24"}, "198.51.101.1", false},
		{[]string{"not-an-ip"}, "203.0.113.7", false}, // a broken list closes, never opens
		{[]string{"203.0.113.7"}, "", false},
		{[]string{"2001:db8::/32"}, "2001:db8::1", true},
	}
	for _, c := range cases {
		if got := clientIPAllowed(c.list, c.ip); got != c.want {
			t.Errorf("clientIPAllowed(%v, %q) = %v, want %v", c.list, c.ip, got, c.want)
		}
	}
}
