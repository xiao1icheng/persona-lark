package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/xiao1icheng/persona-lark/internal/fsatomic"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

const keychainService = "com.persona-lark-studio.vault"

// Meta exposes secret configuration status without ever returning plaintext.
type Meta struct {
	Key        string `json:"key"`
	Configured bool   `json:"configured"`
	Preview    string `json:"preview,omitempty"`
	Backend    string `json:"backend"`
}

// Vault protects credentials using macOS Keychain, Windows DPAPI, or local 0600 AES-256-GCM encryption.
type Vault struct {
	mu          sync.Mutex
	dir         string
	useKeychain bool
	useDPAPI    bool
}

// New opens or initializes a secret vault under dir.
func New(dir string, preferKeychain bool) (*Vault, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create vault dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	useKC := preferKeychain && runtime.GOOS == "darwin"
	if useKC {
		if _, err := exec.LookPath("security"); err != nil {
			useKC = false
		}
	}
	useDPAPI := preferKeychain && runtime.GOOS == "windows" && dpapiAvailable()
	return &Vault{dir: dir, useKeychain: useKC, useDPAPI: useDPAPI}, nil
}

func (v *Vault) lockPath() string { return filepath.Join(v.dir, ".vault.lock") }

// BackendName describes the active storage backend.
func (v *Vault) BackendName() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.backendNameLocked()
}

func (v *Vault) backendNameLocked() string {
	if v.useKeychain {
		return "macos-keychain"
	}
	if v.useDPAPI {
		return "windows-dpapi"
	}
	return "aes256-gcm-file"
}

// Set stores a secret value. Empty values delete the entry.
func (v *Vault) Set(key, value string) error {
	key = sanitizeKey(key)
	if key == "" {
		return errors.New("invalid secret key")
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	return fsatomic.WithLock(v.lockPath(), true, func() error {
		if strings.TrimSpace(value) == "" {
			return v.deleteLocked(key)
		}
		if v.useKeychain {
			if err := v.setKeychain(key, value); err == nil {
				// Also record masked metadata only (never plaintext) for listing.
				_ = v.saveIndexLocked(key, redact.MaskTail(value))
				return nil
			}
			// Fallback gracefully to encrypted local file in headless/CI environments.
			v.useKeychain = false
		}
		if v.useDPAPI {
			if err := v.setDPAPIFileLocked(key, value); err == nil {
				return nil
			}
			// Fallback gracefully if DPAPI is unavailable in restricted service context.
			v.useDPAPI = false
		}
		return v.setEncryptedFileLocked(key, value)
	})
}

// Get retrieves a plaintext secret for transient in-memory use only.
func (v *Vault) Get(key string) (string, error) {
	key = sanitizeKey(key)
	if key == "" {
		return "", errors.New("invalid secret key")
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	var result string
	err := fsatomic.WithLock(v.lockPath(), false, func() error {
		if v.useKeychain {
			if val, err := v.getKeychain(key); err == nil {
				result = val
				return nil
			}
		}
		if v.useDPAPI {
			if val, err := v.getDPAPIFileLocked(key); err == nil {
				result = val
				return nil
			}
		}
		val, err := v.getEncryptedFileLocked(key)
		if err != nil {
			return err
		}
		result = val
		return nil
	})
	return result, err
}

// Delete removes a secret.
func (v *Vault) Delete(key string) error {
	key = sanitizeKey(key)
	if key == "" {
		return errors.New("invalid secret key")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return fsatomic.WithLock(v.lockPath(), true, func() error {
		return v.deleteLocked(key)
	})
}

// Status returns masked metadata for the requested keys without exposing plaintext.
func (v *Vault) Status(keys []string) []Meta {
	v.mu.Lock()
	defer v.mu.Unlock()

	var out []Meta
	_ = fsatomic.WithLock(v.lockPath(), false, func() error {
		idx := v.loadIndexLocked()
		fileMap, _ := v.loadEncryptedMapLocked()
		dpapiMap := map[string]string{}
		if v.useDPAPI {
			dpapiMap, _ = v.loadDPAPIMapLocked()
		}
		backend := v.backendNameLocked()
		out = make([]Meta, 0, len(keys))
		for _, k := range keys {
			sk := sanitizeKey(k)
			meta := Meta{Key: sk, Backend: backend}
			if preview, ok := idx[sk]; ok && preview != "" {
				meta.Configured = true
				meta.Preview = preview
			} else if val, ok := dpapiMap[sk]; ok && val != "" {
				meta.Configured = true
				meta.Preview = redact.MaskTail(val)
			} else if val, ok := fileMap[sk]; ok && val != "" {
				meta.Configured = true
				meta.Preview = redact.MaskTail(val)
			}
			out = append(out, meta)
		}
		return nil
	})
	return out
}

func (v *Vault) deleteLocked(key string) error {
	if v.useKeychain {
		_ = exec.Command("security", "delete-generic-password", "-s", keychainService, "-a", key).Run()
	}
	idx := v.loadIndexLocked()
	delete(idx, key)
	_ = v.writeIndexLocked(idx)

	if v.useDPAPI {
		if data, err := v.loadDPAPIMapLocked(); err == nil {
			if _, ok := data[key]; ok {
				delete(data, key)
				_ = v.writeDPAPIMapLocked(data)
			}
		}
	}
	data, err := v.loadEncryptedMapLocked()
	if err == nil {
		delete(data, key)
		_ = v.writeEncryptedMapLocked(data)
	}
	return nil
}

func quoteSecurityArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' || ch == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(ch)
	}
	b.WriteByte('"')
	return b.String()
}

func (v *Vault) setKeychain(key, value string) error {
	// Reject multiline secrets for `security -i` line protocol so callers safely fall back to AES-256-GCM file.
	if strings.ContainsAny(value, "\r\n\x00") {
		return errors.New("multiline secret not supported via security -i")
	}
	// Pass the secret over stdin via `security -i` instead of `-w <secret>` in argv (invisible to `ps aux`).
	cmd := exec.Command("security", "-i")
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n",
		quoteSecurityArg(keychainService),
		quoteSecurityArg(key),
		quoteSecurityArg(value),
	)
	cmd.Stdin = strings.NewReader(line)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "SecKeychain") || strings.Contains(string(out), "add-generic-password: ") {
		if err == nil {
			err = errors.New("security interactive command reported error")
		}
		return fmt.Errorf("keychain set: %w (%s)", err, redact.Text(string(out), value))
	}
	return nil
}

func (v *Vault) getKeychain(key string) (string, error) {
	cmd := exec.Command("security", "find-generic-password", "-s", keychainService, "-a", key, "-w")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

func (v *Vault) masterKeyPath() string { return filepath.Join(v.dir, "vault.key") }
func (v *Vault) encPath() string       { return filepath.Join(v.dir, "vault.enc") }
func (v *Vault) dpapiPath() string     { return filepath.Join(v.dir, "vault.dpapi") }
func (v *Vault) indexPath() string     { return filepath.Join(v.dir, "vault.index.json") }

func (v *Vault) setDPAPIFileLocked(key, value string) error {
	m, err := v.loadDPAPIMapLocked()
	if err != nil {
		m = map[string]string{}
	}
	m[key] = value
	if err := v.writeDPAPIMapLocked(m); err != nil {
		return err
	}
	return v.saveIndexLocked(key, redact.MaskTail(value))
}

func (v *Vault) getDPAPIFileLocked(key string) (string, error) {
	m, err := v.loadDPAPIMapLocked()
	if err != nil {
		return "", err
	}
	val, ok := m[key]
	if !ok {
		return "", os.ErrNotExist
	}
	return val, nil
}

func (v *Vault) loadDPAPIMapLocked() (map[string]string, error) {
	raw, err := os.ReadFile(v.dpapiPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	blob, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}
	plain, err := dpapiUnprotect(blob)
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func (v *Vault) writeDPAPIMapLocked(m map[string]string) error {
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	protected, err := dpapiProtect(plain)
	if err != nil {
		return err
	}
	encoded := []byte(base64.StdEncoding.EncodeToString(protected) + "\n")
	return writeAtomic(v.dpapiPath(), encoded, 0o600)
}

func (v *Vault) ensureMasterKeyLocked() ([]byte, error) {
	p := v.masterKeyPath()
	if b, err := os.ReadFile(p); err == nil && len(b) == 32 {
		return b, nil
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, err
	}
	if err := writeAtomic(p, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func (v *Vault) setEncryptedFileLocked(key, value string) error {
	m, err := v.loadEncryptedMapLocked()
	if err != nil {
		m = map[string]string{}
	}
	m[key] = value
	if err := v.writeEncryptedMapLocked(m); err != nil {
		return err
	}
	return v.saveIndexLocked(key, redact.MaskTail(value))
}

func (v *Vault) getEncryptedFileLocked(key string) (string, error) {
	m, err := v.loadEncryptedMapLocked()
	if err != nil {
		return "", err
	}
	val, ok := m[key]
	if !ok {
		return "", os.ErrNotExist
	}
	return val, nil
}

func (v *Vault) loadEncryptedMapLocked() (map[string]string, error) {
	raw, err := os.ReadFile(v.encPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	key, err := v.ensureMasterKeyLocked()
	if err != nil {
		return nil, err
	}
	blob, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(blob) < gcm.NonceSize() {
		return nil, errors.New("corrupted vault file")
	}
	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func (v *Vault) writeEncryptedMapLocked(m map[string]string) error {
	key, err := v.ensureMasterKeyLocked()
	if err != nil {
		return err
	}
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	ciphertext := gcm.Seal(nonce, nonce, plain, nil)
	encoded := []byte(base64.StdEncoding.EncodeToString(ciphertext) + "\n")
	return writeAtomic(v.encPath(), encoded, 0o600)
}

func (v *Vault) loadIndexLocked() map[string]string {
	b, err := os.ReadFile(v.indexPath())
	if err != nil {
		return map[string]string{}
	}
	var idx map[string]string
	if err := json.Unmarshal(b, &idx); err != nil || idx == nil {
		return map[string]string{}
	}
	return idx
}

func (v *Vault) saveIndexLocked(key, preview string) error {
	idx := v.loadIndexLocked()
	idx[key] = preview
	return v.writeIndexLocked(idx)
}

func (v *Vault) writeIndexLocked(idx map[string]string) error {
	b, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(v.indexPath(), append(b, '\n'), 0o600)
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	return fsatomic.WriteFileAtomic(path, data, perm)
}

func sanitizeKey(k string) string {
	k = strings.TrimSpace(k)
	if k == "" || len(k) > 128 {
		return ""
	}
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return ""
	}
	return k
}
