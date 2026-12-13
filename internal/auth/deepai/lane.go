package deepai

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// LaneTheosVersion matches DeepAI Code 0.3.59 lane header.
	LaneTheosVersion = "9"
	headerTheos      = "X-DeepAI-Code-Theos"
	headerInstance   = "X-DeepAI-Code-Instance"
	headerMachine    = "X-DeepAI-Code-Machine"
	headerCheckIn    = "X-DeepAI-Code-Check-In"
	headerBeacon     = "X-DeepAI-Code-Beacon"
	headerProof      = "X-DeepAI-Code-Proof"
	headerAPIKey     = "Api-Key"
)

var (
	instanceOnce sync.Once
	instanceID   string

	checkInMu   sync.Mutex
	checkInNonce string
	checkInUntil time.Time
)

// InstanceID returns a process-stable 16-byte hex instance id.
func InstanceID() string {
	instanceOnce.Do(func() {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			sum := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
			instanceID = hex.EncodeToString(sum[:16])
			return
		}
		instanceID = hex.EncodeToString(raw)
	})
	return instanceID
}

// DesktopVersion returns the client version string used in beacons/proofs.
func DesktopVersion() string {
	if v := strings.TrimSpace(os.Getenv("DEEPAI_DESKTOP_VERSION")); v != "" {
		return v
	}
	return DefaultDesktopVersion
}

// AccountDigest returns sha256(apiKey) hex, used in check-in proofs.
func AccountDigest(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

// ApplyLaneHeaders sets DeepAI Code lane identity headers on an outbound request.
func ApplyLaneHeaders(req *http.Request, apiKey string) {
	if req == nil {
		return
	}
	req.Header.Set(headerTheos, LaneTheosVersion)
	req.Header.Set(headerInstance, InstanceID())
	if machine := MachineIDDigest(req.Context()); machine != "" {
		req.Header.Set(headerMachine, machine)
	}
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set(headerAPIKey, apiKey)
	}
}

// EnsureCheckedIn performs /theos check-in when needed and returns call-proof headers for chat.
// Without DEEPAI_ATTEST_HELPER (DeepAI Code resource-monitor --attest), proof may be empty
// and the upstream can refuse with check_in_refused / machine_required.
func EnsureCheckedIn(ctx context.Context, apiBase, apiKey string, httpClient *http.Client) (map[string]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("deepai: api key required for check-in")
	}

	checkInMu.Lock()
	defer checkInMu.Unlock()
	now := time.Now()
	if checkInNonce == "" || now.After(checkInUntil) {
		if err := refreshCheckInLocked(ctx, apiBase, apiKey, httpClient); err != nil {
			return nil, err
		}
	}
	out := map[string]string{}
	if checkInNonce != "" {
		out[headerCheckIn] = checkInNonce
	}
	return out, nil
}

func refreshCheckInLocked(ctx context.Context, apiBase, apiKey string, httpClient *http.Client) error {
	url := ModelBase(apiBase) + "/theos"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	ApplyLaneHeaders(req, apiKey)
	req.Header.Set(headerBeacon, beacon())
	if checkInNonce != "" {
		req.Header.Set(headerCheckIn, checkInNonce)
	}
	machine := MachineIDDigest(ctx)
	if proof := askAttest(ctx, map[string]string{
		"n": checkInNonce,
		"a": AccountDigest(apiKey),
		"m": machine,
		"i": InstanceID(),
		"v": DesktopVersion(),
	}); proof != "" {
		req.Header.Set(headerProof, proof)
	}
	resp, errDo := httpClient.Do(req)
	if errDo != nil {
		return errDo
	}
	defer resp.Body.Close()
	var payload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Still accept check_in from refusal bodies when present.
		if nonce, seconds := readCheckIn(payload); nonce != "" {
			checkInNonce = nonce
			checkInUntil = time.Now().Add(time.Duration(seconds) * time.Second)
			return nil
		}
		return fmt.Errorf("deepai: theos check-in status %d", resp.StatusCode)
	}
	if nonce, seconds := readCheckIn(payload); nonce != "" {
		checkInNonce = nonce
		checkInUntil = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	return nil
}

func readCheckIn(payload map[string]any) (string, float64) {
	raw, ok := payload["check_in"].(map[string]any)
	if !ok {
		return "", 0
	}
	nonce, _ := raw["nonce"].(string)
	seconds, _ := raw["seconds"].(float64)
	if matched, _ := regexpMatch32Hex(nonce); !matched || seconds <= 0 {
		return "", 0
	}
	return nonce, seconds
}

func regexpMatch32Hex(s string) (bool, error) {
	if len(s) != 32 {
		return false, nil
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false, nil
		}
	}
	return true, nil
}

func beacon() string {
	return fmt.Sprintf("v=%s;up=%d", DesktopVersion(), int(time.Since(processStart).Seconds()))
}

var processStart = time.Now()

// CallProofHeader returns X-DeepAI-Code-Proof for a chat body using the last check-in nonce.
func CallProofHeader(ctx context.Context, body []byte) string {
	checkInMu.Lock()
	nonce := checkInNonce
	checkInMu.Unlock()
	if nonce == "" {
		return ""
	}
	sum := sha256.Sum256(body)
	return askAttest(ctx, map[string]string{
		"n": nonce,
		"b": hex.EncodeToString(sum[:]),
	})
}

func askAttest(ctx context.Context, request map[string]string) string {
	helper := strings.TrimSpace(os.Getenv("DEEPAI_ATTEST_HELPER"))
	if helper == "" && runtime.GOOS == "windows" {
		// Common DeepAI Code install layout on Windows.
		candidates := []string{
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "DeepAI Code", "resources", "app.asar.unpacked", "apps", "desktop", "prod-resources", "resource-monitor", "t3-resource-monitor.exe"),
		}
		for _, c := range candidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				helper = c
				break
			}
		}
	}
	if helper == "" {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, helper, "--attest")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ""
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ""
	}
	if errStart := cmd.Start(); errStart != nil {
		return ""
	}
	enc := json.NewEncoder(stdin)
	_ = enc.Encode(request)
	_ = stdin.Close()
	scanner := bufio.NewScanner(stdout)
	var line string
	if scanner.Scan() {
		line = strings.TrimSpace(scanner.Text())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if matched, _ := regexpMatchHex24_64(line); matched {
		return line
	}
	return ""
}

func regexpMatchHex24_64(s string) (bool, error) {
	n := len(s)
	if n < 24 || n > 64 {
		return false, nil
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false, nil
		}
	}
	return true, nil
}
