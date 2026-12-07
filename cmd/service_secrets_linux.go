//go:build linux

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A service installed with "-t TOKEN" keeps the node token in a world-readable
// service file and in the process arguments, where every local user can read
// it and impersonate the node. protectServiceSecrets moves the token (and the
// auto-discovery key) into a root-only config file next to the binary and
// rewrites the service definition to "--config FILE". It only touches a
// systemd unit or OpenRC script that it can prove is this very service, and
// leaves everything alone when anything looks unfamiliar.
//
// It returns true when the process should exit so the service manager starts
// it again with the new arguments.
func protectServiceSecrets() bool {
	if os.Geteuid() != 0 || flags.ConfigFile != "" {
		return false
	}
	secrets := map[string]string{}
	if flags.Token != "" && slices.Contains(os.Args, flags.Token) {
		secrets["token"] = flags.Token
	}
	if flags.AutoDiscoveryKey != "" && slices.Contains(os.Args, flags.AutoDiscoveryKey) {
		secrets["auto_discovery_key"] = flags.AutoDiscoveryKey
	}
	if len(secrets) == 0 {
		return false
	}
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	configPath := filepath.Join(filepath.Dir(executable), "agent-secrets.json")
	if strings.ContainsAny(configPath, " \t\"'\\$") {
		return false
	}
	servicePath, openrcName := currentServiceFile()
	if servicePath == "" {
		return false
	}
	info, err := os.Lstat(servicePath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	original, err := os.ReadFile(servicePath)
	if err != nil || !bytes.Contains(original, []byte(executable)) {
		return false
	}
	rewritten, ok := moveSecretsToConfig(string(original), secrets, configPath)
	if !ok {
		return false
	}
	encoded, _ := json.Marshal(secrets)
	if err := writeFileAtomic(configPath, encoded, 0o600); err != nil {
		log.Println("Could not protect the service token:", err)
		return false
	}
	if err := writeFileAtomic(servicePath, []byte(rewritten), info.Mode().Perm()); err != nil {
		log.Println("Could not protect the service token:", err)
		return false
	}
	log.Printf("Moved the node token out of %s into %s (root only); restarting the service.", servicePath, configPath)
	if openrcName != "" {
		// supervise-daemon keeps the old arguments until the service is restarted.
		restart := exec.Command("rc-service", openrcName, "restart")
		restart.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := restart.Start(); err != nil {
			log.Println("Restart the service to finish:", err)
		}
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "systemctl", "daemon-reload").Run(); err != nil {
		log.Println("systemctl daemon-reload failed; the new arguments apply after the next reload:", err)
		return false
	}
	return true
}

// currentServiceFile returns the definition of the service this process runs
// as: a systemd unit (from the process cgroup) or an OpenRC script.
func currentServiceFile() (path, openrcName string) {
	// OpenRC's supervise-daemon does not export the service name; it is the
	// first argument of the parent process: "supervise-daemon NAME --start ...".
	if parent, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", os.Getppid())); err == nil {
		args := strings.Split(string(parent), "\x00")
		if len(args) > 1 && filepath.Base(args[0]) == "supervise-daemon" {
			name := args[1]
			script := filepath.Join("/etc/init.d", name)
			if head, err := os.ReadFile(script); err == nil && name == filepath.Base(name) && bytes.HasPrefix(head, []byte("#!/sbin/openrc-run")) {
				return script, name
			}
			return "", ""
		}
	}
	cgroups, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(cgroups)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		unit := filepath.Base(parts[2])
		if strings.HasSuffix(unit, ".service") && !strings.HasPrefix(unit, "user@") {
			return filepath.Join("/etc/systemd/system", unit), ""
		}
	}
	return "", ""
}

var secretFlags = map[string]string{"token": `-t|--token`, "auto_discovery_key": `--auto-discovery`}

// moveSecretsToConfig removes each secret option from a service definition and
// adds "--config path" in its place. It refuses unless every secret appears
// exactly once as an option value and is gone afterwards.
func moveSecretsToConfig(content string, secrets map[string]string, configPath string) (string, bool) {
	replacement := " --config " + configPath
	for _, key := range []string{"token", "auto_discovery_key"} {
		value, present := secrets[key]
		if !present {
			continue
		}
		pattern := regexp.MustCompile(`[ \t]+(?:` + secretFlags[key] + `)(?:[ \t]+|=)` + regexp.QuoteMeta(value) + `([ \t"\r\n]|$)`)
		if len(pattern.FindAllStringIndex(content, -1)) != 1 {
			return "", false
		}
		content = pattern.ReplaceAllString(content, strings.ReplaceAll(replacement, "$", "$$")+"${1}")
		replacement = ""
		if strings.Contains(content, value) {
			return "", false
		}
	}
	if replacement != "" || strings.Count(content, "--config ") != 1 {
		return "", false
	}
	return content, true
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".komari-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
