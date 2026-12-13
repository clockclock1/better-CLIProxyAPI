package deepai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	uuidPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	smbiosPlaceholders = map[string]struct{}{
		"00000000-0000-0000-0000-000000000000": {},
		"ffffffff-ffff-ffff-ffff-ffffffffffff": {},
		"03000200-0400-0500-0006-000700080009": {},
	}

	machineOnce sync.Once
	machineID   string
	machineOK   bool
)

// MachineIDDigest returns sha256(hex) of a stable machine identifier, or "" when unavailable.
func MachineIDDigest(ctx context.Context) string {
	machineOnce.Do(func() {
		raw := detectMachineRaw(ctx)
		if raw == "" {
			return
		}
		sum := sha256.Sum256([]byte(raw))
		machineID = hex.EncodeToString(sum[:])
		machineOK = true
	})
	if !machineOK {
		return ""
	}
	return machineID
}

func detectMachineRaw(ctx context.Context) string {
	if ctx == nil {
		ctx = context.Background()
	}
	switch runtime.GOOS {
	case "darwin":
		out, _ := runCmd(ctx, "ioreg", "-rd1", "-c", "IOPlatformExpertDevice")
		if m := regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([^"]+)"`).FindStringSubmatch(out); len(m) == 2 && uuidPattern.MatchString(m[1]) {
			return strings.ToLower(m[1])
		}
	case "windows":
		out, _ := runCmd(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", "(Get-CimInstance Win32_ComputerSystemProduct).UUID")
		if id := parseUUIDLine(out); id != "" {
			return id
		}
		out, _ = runCmd(ctx, "reg", "query", `HKLM\SOFTWARE\Microsoft\Cryptography`, "/v", "MachineGuid")
		if m := regexp.MustCompile(`(?i)MachineGuid\s+REG_SZ\s+([0-9a-f-]+)`).FindStringSubmatch(out); len(m) == 2 {
			id := strings.ToLower(strings.TrimSpace(m[1]))
			if uuidPattern.MatchString(id) {
				if _, bad := smbiosPlaceholders[id]; !bad {
					return id
				}
			}
		}
	case "linux":
		for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(string(raw)))
			if matched, _ := regexp.MatchString(`^[0-9a-f]{32}$`, id); matched && !regexp.MustCompile(`^0+$`).MatchString(id) {
				return id
			}
		}
	}
	return ""
}

func parseUUIDLine(out string) string {
	id := strings.ToLower(strings.TrimSpace(out))
	if !uuidPattern.MatchString(id) {
		return ""
	}
	if _, bad := smbiosPlaceholders[id]; bad {
		return ""
	}
	return id
}

func runCmd(ctx context.Context, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	out, err := cmd.Output()
	return string(out), err
}
