package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Minimal pure-Go ADB client for driving an Android TV (NVIDIA Shield) over
// TCP:5555. It speaks just enough of the ADB wire protocol to authenticate and
// run `shell:input keyevent <N>`, so the app stays dependency-free and the
// container image stays `FROM scratch` (no adb binary / adb server needed).

// ADB command identifiers.
const (
	aCNXN = 0x4e584e43 // "CNXN"
	aAUTH = 0x48545541 // "AUTH"
	aOPEN = 0x4e45504f // "OPEN"
	aOKAY = 0x59414b4f // "OKAY"
	aCLSE = 0x45534c43 // "CLSE"
	aWRTE = 0x45545257 // "WRTE"
)

// AUTH sub-types.
const (
	authToken     = 1
	authSignature = 2
	authRSAPubKey = 3
)

const adbVersion = 0x01000001
const adbMaxData = 0x40000 // 256 KiB

func shieldAddr() string {
	if v := os.Getenv("SHIELD_ADDR"); v != "" {
		return v
	}
	return "192.168.67.145:5555" // TODO: Magic Number
}

func adbKeyPath() string {
	if v := os.Getenv("ADB_KEY_PATH"); v != "" {
		return v
	}
	// Default to adb's standard key location so we reuse the key adb already had
	// authorized on the device — no repeat "allow debugging" prompt, and it's
	// stable across restarts. Falls back to a container path when HOME is unset
	// (e.g. FROM scratch, where docker-compose sets ADB_KEY_PATH explicitly).
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".android", "adbkey")
	}
	return "/data/adbkey"
}

// Android keycodes for the buttons we expose. See KeyEvent.KEYCODE_* constants.
var shieldKeycodes = map[string]int{
	"power":      26,
	"home":       3,
	"back":       4,
	"up":         19,
	"down":       20,
	"left":       21,
	"right":      22,
	"ok":         23,
	"playpause":  85,
	"volumeup":   24,
	"volumedown": 25,
}

func shieldHandler(w http.ResponseWriter, r *http.Request) {
	cmd := strings.ToLower(r.PathValue("command"))
	code, ok := shieldKeycodes[cmd]
	if !ok {
		fmt.Fprintf(w, "Invalid Command: %s", cmd)
		return
	}
	if err := shieldSend(code); err != nil {
		msg := fmt.Sprintf("Error: %s", err)
		fmt.Println(msg)
		fmt.Fprint(w, msg)
		return
	}
	fmt.Fprintf(w, "Shield: %s", cmd)
}

// ---- Apps -------------------------------------------------------------------

// shieldAppNames maps Android TV package names to friendly labels. Only apps
// that are both installed on the device (discovered via query-activities) and
// present here surface as launch buttons, which keeps the list to recognizable
// media apps rather than every launchable activity (settings, file managers…).
var shieldAppNames = map[string]string{
	"com.google.android.youtube.tv":             "YouTube",
	"com.google.android.youtube.tvmusic":        "YouTube Music",
	"com.google.android.apps.youtube.unplugged": "YouTube TV",
	"com.netflix.ninja":                         "Netflix",
	"com.amazon.amazonvideo.livingroom":         "Prime Video",
	"com.amazon.music.tv":                       "Amazon Music",
	"com.imdbtv.livingroom":                     "Freevee",
	"com.plexapp.android":                       "Plex",
	"org.jellyfin.androidtv":                    "Jellyfin",
	"org.xbmc.kodi":                             "Kodi",
	"tv.pluto.android":                          "Pluto TV",
	"tv.twitch.android.app":                     "Twitch",
	"com.wbd.stream":                            "Max",
	"com.cbs.ott":                               "Paramount+",
	"com.hulu.plus":                             "Hulu",
	"com.disney.disneyplus":                     "Disney+",
	"com.peacocktv.peacockandroid":              "Peacock",
	"com.spotify.tv.android":                    "Spotify",
	"com.apple.atve.androidtv.appletv":          "Apple TV",
	"com.sling":                                 "Sling TV",
	"com.nvidia.tegrazone3":                     "GeForce Now",
	"com.limelight":                             "Moonlight",
	"com.retroarch":                             "RetroArch",
	"air.com.vudu.air.DownloaderTablet":         "Vudu",
	"com.google.android.videos":                 "Google TV",
	"com.google.android.tv":                     "Live Channels",
	"com.google.android.play.games":             "Play Games",
}

type shieldApp struct {
	Pkg  string
	Name string
}

// shieldApps returns the app buttons to render. By default it queries the
// device for installed leanback-launchable packages and keeps the ones we have
// friendly names for. Set SHIELD_APPS to a comma-separated, ordered package
// list to override with an explicit, pinned set of favorites.
func shieldApps() ([]shieldApp, error) {
	if v := os.Getenv("SHIELD_APPS"); v != "" {
		var apps []shieldApp
		for _, pkg := range strings.Split(v, ",") {
			pkg = strings.TrimSpace(pkg)
			if validPackage(pkg) {
				apps = append(apps, shieldApp{Pkg: pkg, Name: appLabel(pkg)})
			}
		}
		return apps, nil
	}

	out, err := shieldExec("shell:cmd package query-activities --brief " +
		"-a android.intent.action.MAIN -c android.intent.category.LEANBACK_LAUNCHER")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var apps []shieldApp
	for _, pkg := range parsePackages(out) {
		name, known := shieldAppNames[pkg]
		if !known || seen[pkg] {
			continue
		}
		seen[pkg] = true
		apps = append(apps, shieldApp{Pkg: pkg, Name: name})
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	return apps, nil
}

// parsePackages extracts the package names from `cmd package query-activities
// --brief` output, whose lines contain "com.pkg.name/com.pkg.Activity" tokens.
func parsePackages(out string) []string {
	var pkgs []string
	for _, field := range strings.Fields(out) {
		slash := strings.IndexByte(field, '/')
		if slash <= 0 {
			continue
		}
		pkg := field[:slash]
		if validPackage(pkg) && strings.Contains(pkg, ".") {
			pkgs = append(pkgs, pkg)
		}
	}
	return pkgs
}

func appLabel(pkg string) string {
	if name, ok := shieldAppNames[pkg]; ok {
		return name
	}
	parts := strings.Split(pkg, ".")
	return parts[len(parts)-1]
}

// validPackage guards against shell injection: package names sent into the adbd
// shell service are restricted to Android's legal package-name characters.
func validPackage(pkg string) bool {
	if pkg == "" {
		return false
	}
	for _, r := range pkg {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_':
		default:
			return false
		}
	}
	return true
}

// shieldAppsHandler renders the app launch buttons (htmx loads this into the panel).
func shieldAppsHandler(w http.ResponseWriter, r *http.Request) {
	apps, err := shieldApps()
	if err != nil {
		fmt.Fprintf(w, "<span style=\"color: var(--muted)\">Could not load apps: %s</span>", html.EscapeString(err.Error()))
		return
	}
	if len(apps) == 0 {
		fmt.Fprint(w, "<span style=\"color: var(--muted)\">No known apps installed.</span>")
		return
	}
	for _, a := range apps {
		fmt.Fprintf(w, "<button hx-get=\"/shield/launch/%s\" hx-target=\"#status-text\" hx-indicator=\"#activity\">%s</button>",
			url.PathEscape(a.Pkg), html.EscapeString(a.Name))
	}
}

// shieldLaunchHandler launches an app by package via monkey's leanback intent.
func shieldLaunchHandler(w http.ResponseWriter, r *http.Request) {
	pkg := r.PathValue("package")
	if !validPackage(pkg) {
		fmt.Fprint(w, "Invalid package")
		return
	}
	if _, err := shieldExec("shell:monkey -p " + pkg + " -c android.intent.category.LEANBACK_LAUNCHER 1"); err != nil {
		msg := fmt.Sprintf("Error: %s", err)
		fmt.Println(msg)
		fmt.Fprint(w, msg)
		return
	}
	fmt.Fprintf(w, "Launched %s", appLabel(pkg))
}

// ---- Persistent connection --------------------------------------------------

var shieldMu sync.Mutex
var shieldConn *adbConn

// shieldSend drives one keyevent over the reused connection.
func shieldSend(keycode int) error {
	_, err := shieldExec(fmt.Sprintf("shell:input keyevent %d", keycode))
	return err
}

// shieldExec runs one ADB service on the lazily-(re)connected persistent
// connection and returns its output. The D-pad gets pressed rapidly, so the
// authenticated connection is reused across calls; on any I/O error we drop it
// and reconnect once before retrying.
func shieldExec(service string) (string, error) {
	shieldMu.Lock()
	defer shieldMu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		if shieldConn == nil {
			c, err := adbDial(shieldAddr())
			if err != nil {
				return "", err
			}
			shieldConn = c
		}
		out, err := shieldConn.run(service)
		if err != nil {
			shieldConn.close()
			shieldConn = nil
			continue // reconnect and retry once
		}
		return out, nil
	}
	return "", fmt.Errorf("shield command failed after reconnect")
}

// ---- ADB protocol -----------------------------------------------------------

type adbConn struct {
	conn   net.Conn
	nextID uint32 // monotonic stream local-id; incremented per run under shieldMu
}

func adbDial(addr string) (*adbConn, error) {
	key, err := loadOrCreateKey(adbKeyPath())
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	c := &adbConn{conn: conn}
	if err := c.handshake(key); err != nil {
		conn.Close()
		return nil, err
	}
	fmt.Println("Connected to Shield")
	return c, nil
}

func (c *adbConn) close() {
	if c != nil && c.conn != nil {
		c.conn.Close()
	}
}

// handshake performs CNXN and the AUTH challenge/response.
func (c *adbConn) handshake(key *rsa.PrivateKey) error {
	c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	defer c.conn.SetDeadline(time.Time{})

	if err := c.send(aCNXN, adbVersion, adbMaxData, []byte("host::\x00")); err != nil {
		return err
	}

	// The device answers each AUTH TOKEN challenge until a signature matches an
	// authorized key. We sign the first token; if challenged again the key is
	// unknown, so we offer the public key (triggering the on-TV prompt) and then
	// sign the next token with the now-authorized key.
	sentPubKey := false
	for attempts := 0; attempts < 4; attempts++ {
		cmd, _, _, data, err := c.recv()
		if err != nil {
			return err
		}
		switch cmd {
		case aCNXN:
			return nil // authenticated / connected
		case aAUTH:
			if attempts == 1 && !sentPubKey {
				// Signature was rejected: offer our public key once.
				if err := c.send(aAUTH, authRSAPubKey, 0, androidPublicKey(key)); err != nil {
					return err
				}
				sentPubKey = true
				continue
			}
			sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, data)
			if err != nil {
				return err
			}
			if err := c.send(aAUTH, authSignature, 0, sig); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected adb command 0x%08x during handshake", cmd)
		}
	}
	return fmt.Errorf("shield authentication failed")
}

// run opens a service stream, collects its output, and closes it.
func (c *adbConn) run(service string) (string, error) {
	c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer c.conn.SetDeadline(time.Time{})

	// Each stream needs a unique local id. Reusing one (e.g. always 1) races with
	// the previous stream's teardown on the shared connection, so adbd sometimes
	// rejects the new OPEN or we read a stale CLSE — surfacing as an intermittent
	// empty result. Ids are handed out under shieldMu, so no atomics are needed.
	c.nextID++
	localID := c.nextID
	if err := c.send(aOPEN, localID, 0, []byte(service+"\x00")); err != nil {
		return "", err
	}
	var out strings.Builder
	for {
		cmd, arg0, arg1, data, err := c.recv()
		if err != nil {
			return "", err
		}
		if arg1 != localID {
			continue // stray message for a previous, already-closed stream
		}
		switch cmd {
		case aOKAY:
			// stream ready; keep reading for WRTE/CLSE
		case aWRTE:
			// Collect output and ACK so adbd keeps going, then keep reading.
			out.Write(data)
			if err := c.send(aOKAY, localID, arg0, nil); err != nil {
				return out.String(), err
			}
		case aCLSE:
			c.send(aCLSE, localID, arg0, nil)
			return out.String(), nil
		default:
			return "", fmt.Errorf("unexpected adb command 0x%08x running %q", cmd, service)
		}
	}
}

// send writes one ADB message (24-byte header + payload).
func (c *adbConn) send(cmd, arg0, arg1 uint32, data []byte) error {
	var checksum uint32
	for _, b := range data {
		checksum += uint32(b)
	}
	header := make([]byte, 24)
	binary.LittleEndian.PutUint32(header[0:], cmd)
	binary.LittleEndian.PutUint32(header[4:], arg0)
	binary.LittleEndian.PutUint32(header[8:], arg1)
	binary.LittleEndian.PutUint32(header[12:], uint32(len(data)))
	binary.LittleEndian.PutUint32(header[16:], checksum)
	binary.LittleEndian.PutUint32(header[20:], cmd^0xffffffff)
	if _, err := c.conn.Write(header); err != nil {
		return err
	}
	if len(data) > 0 {
		if _, err := c.conn.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// recv reads one ADB message and returns its command, args, and payload.
func (c *adbConn) recv() (cmd, arg0, arg1 uint32, data []byte, err error) {
	header := make([]byte, 24)
	if _, err = io.ReadFull(c.conn, header); err != nil {
		return
	}
	cmd = binary.LittleEndian.Uint32(header[0:])
	arg0 = binary.LittleEndian.Uint32(header[4:])
	arg1 = binary.LittleEndian.Uint32(header[8:])
	dataLen := binary.LittleEndian.Uint32(header[12:])
	if dataLen > 0 {
		data = make([]byte, dataLen)
		if _, err = io.ReadFull(c.conn, data); err != nil {
			return
		}
	}
	return
}

// ---- Keys -------------------------------------------------------------------

// loadOrCreateKey reads a PKCS#8 PEM private key (adb's ~/.android/adbkey format),
// generating and persisting one if the file is absent.
func loadOrCreateKey(path string) (*rsa.PrivateKey, error) {
	pemBytes, err := os.ReadFile(path)
	if err == nil {
		block, _ := pem.Decode(pemBytes)
		if block == nil {
			return nil, fmt.Errorf("no PEM block in %s", path)
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		key, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s is not an RSA private key", path)
		}
		fmt.Printf("Using adb key %s\n", path)
		return key, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}

	// No key yet: generate one and persist it so the Shield authorization sticks
	// across restarts. If we can't persist, fail loudly — an ephemeral key would
	// re-prompt on the device every restart.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("cannot create dir for adb key %s: %w", path, err)
	}
	if err := os.WriteFile(path, out, 0600); err != nil {
		return nil, fmt.Errorf("cannot persist adb key to %s (set ADB_KEY_PATH to a writable path): %w", path, err)
	}
	fmt.Printf("Generated new adb key at %s — approve the prompt on the Shield once.\n", path)
	return key, nil
}

// androidPublicKey encodes an RSA public key in the format adbd expects for the
// AUTH RSAPUBLICKEY message (per Android's android_pubkey.c): a 524-byte struct,
// base64-encoded, followed by a space and an identifying name.
func androidPublicKey(key *rsa.PrivateKey) []byte {
	const words = 2048 / 32 // 64
	n := key.N

	// n0inv = -(N^-1) mod 2^32, computed on the low 32 bits of the modulus.
	r32 := new(big.Int).Lsh(big.NewInt(1), 32)
	n0 := new(big.Int).Mod(n, r32)
	n0inv := new(big.Int).ModInverse(n0, r32)
	n0inv.Sub(r32, n0inv) // negate mod 2^32

	// rr = (2^2048)^2 mod N = 2^4096 mod N (Montgomery R^2).
	rr := new(big.Int).Lsh(big.NewInt(1), 4096)
	rr.Mod(rr, n)

	buf := make([]byte, 4+4+256+256+4)
	binary.LittleEndian.PutUint32(buf[0:], words)
	binary.LittleEndian.PutUint32(buf[4:], uint32(n0inv.Uint64()))
	putLittleEndian(buf[8:8+256], n)
	putLittleEndian(buf[8+256:8+512], rr)
	binary.LittleEndian.PutUint32(buf[8+512:], uint32(key.E))

	encoded := base64.StdEncoding.EncodeToString(buf)
	return []byte(encoded + " denonapi@docker\x00")
}

// putLittleEndian writes v into dst as little-endian, zero-padded to len(dst).
func putLittleEndian(dst []byte, v *big.Int) {
	be := v.Bytes() // big-endian, no leading zeros
	for i, b := range be {
		dst[len(be)-1-i] = b
	}
}
