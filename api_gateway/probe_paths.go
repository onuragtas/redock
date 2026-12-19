package api_gateway

import (
	"path"
	"strings"
)

// probeNames are files no site should expose and that scanners request on
// every host they find: secrets, VCS metadata, editor and AI-tool notes.
var probeNames = map[string]bool{
	".env": true, ".env.local": true, ".env.production": true, ".env.example": true,
	"env.js": true, "config.js": true, "config.json": true, "settings.json": true,
	"credentials": true, "credentials.json": true, "secrets.json": true,
	"id_rsa": true, "id_ed25519": true, ".htpasswd": true, ".npmrc": true,
	"wp-login.php": true, "xmlrpc.php": true, "phpinfo.php": true, "info.php": true,
	"claude.md": true, "readme.md": true, "agents.md": true, ".ds_store": true,
	"web.config": true, "docker-compose.yml": true, "docker-compose.yaml": true,
}

// probePrefixes are directories only scanners ask for.
var probePrefixes = []string{
	"/.git/", "/.svn/", "/.hg/", "/.aws/", "/.ssh/", "/.vscode/", "/.idea/",
	"/wp-admin/", "/wp-content/", "/wp-includes/", "/phpmyadmin/", "/cgi-bin/",
	"/vendor/phpunit/", "/actuator/",
}

// isProbePath reports whether p is a typical vulnerability-scanner request.
// Only used together with a 404: a site that does serve such a file is not
// affected.
func isProbePath(p string) bool {
	lp := strings.ToLower(p)
	for _, pre := range probePrefixes {
		if strings.HasPrefix(lp, pre) || lp == strings.TrimSuffix(pre, "/") {
			return true
		}
	}
	return probeNames[path.Base(lp)]
}
