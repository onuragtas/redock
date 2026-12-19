package api_gateway

import "testing"

func TestIsProbePath(t *testing.T) {
	for _, p := range []string{"/.env", "/js/env.js", "/CLAUDE.md", "/README.md", "/config.js", "/.git/config", "/wp-login.php", "/a/b/.env"} {
		if !isProbePath(p) {
			t.Errorf("%s not treated as a probe", p)
		}
	}
	for _, p := range []string{"/", "/api/v1/user/sign/in", "/assets/index-1.js", "/docs/guide"} {
		if isProbePath(p) {
			t.Errorf("%s treated as a probe", p)
		}
	}
}
