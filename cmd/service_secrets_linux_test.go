//go:build linux

package cmd

import (
	"strings"
	"testing"
)

func TestMoveSecretsToConfig(t *testing.T) {
	const config = "/opt/komari/agent-secrets.json"
	cases := []struct {
		name, in, want string
		secrets        map[string]string
		ok             bool
	}{
		{"systemd", "ExecStart=/opt/komari/agent -e https://p.example -t abcDEF123 --disable-web-ssh\nRestart=always\n",
			"ExecStart=/opt/komari/agent -e https://p.example --config " + config + " --disable-web-ssh\nRestart=always\n", map[string]string{"token": "abcDEF123"}, true},
		{"token last", "ExecStart=/opt/komari/agent -e https://p.example --token abcDEF123\n",
			"ExecStart=/opt/komari/agent -e https://p.example --config " + config + "\n", map[string]string{"token": "abcDEF123"}, true},
		{"openrc", "command_args=\"-e https://p.example -t abcDEF123\"\n",
			"command_args=\"-e https://p.example --config " + config + "\"\n", map[string]string{"token": "abcDEF123"}, true},
		{"equals", "ExecStart=/a -e https://p.example --token=abcDEF123 -i 3\n",
			"ExecStart=/a -e https://p.example --config " + config + " -i 3\n", map[string]string{"token": "abcDEF123"}, true},
		{"discovery", "ExecStart=/a -e https://p.example --auto-discovery KEY99 -i 3\n",
			"ExecStart=/a -e https://p.example --config " + config + " -i 3\n", map[string]string{"auto_discovery_key": "KEY99"}, true},
		{"prefix is not a match", "ExecStart=/a -t abcDEF123456\n", "", map[string]string{"token": "abcDEF123"}, false},
		{"token elsewhere too", "ExecStart=/a -t abcDEF123\n# abcDEF123\n", "", map[string]string{"token": "abcDEF123"}, false},
		{"already has config", "ExecStart=/a --config /x.json -t abcDEF123\n", "", map[string]string{"token": "abcDEF123"}, false},
		{"missing", "ExecStart=/a -e https://p.example\n", "", map[string]string{"token": "abcDEF123"}, false},
	}
	for _, c := range cases {
		got, ok := moveSecretsToConfig(c.in, c.secrets, config)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s: got %q, %v", c.name, got, ok)
		}
		if ok && strings.Contains(got, "abcDEF123") {
			t.Errorf("%s: secret left behind", c.name)
		}
	}
}
