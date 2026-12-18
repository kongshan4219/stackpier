package material

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"os"
	"strings"
)

func (s *Store) Initialize() error {
	s.once.Do(func() {
		s.initErr = s.initialize()
	})
	return s.initErr
}

func (s *Store) initialize() error {
	if s.data == "" || s.db == nil {
		return ErrKey
	}
	if err := ensureData(s.data); err != nil {
		return err
	}
	root, err := s.root()
	if err != nil {
		return err
	}
	defer root.Close()
	if err = s.db.QueryRow("SELECT key_id FROM certificate_settings WHERE id=1").Scan(&s.keyID); err != nil {
		return err
	}
	k, err := root.read(master, 0600)
	if err != nil && !os.IsNotExist(err) {
		return ErrKey
	}
	if s.keyID == "" {
		var existing bool
		if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM cloudflare_credentials)
 OR EXISTS(SELECT 1 FROM certificate_accounts) OR EXISTS(SELECT 1 FROM certificate_orders)
 OR EXISTS(SELECT 1 FROM certificate_key_operations)
 OR EXISTS(SELECT 1 FROM certificate_versions) OR EXISTS(SELECT 1 FROM certificate_requests)
 OR EXISTS(SELECT 1 FROM certificate_runs WHERE sealed_input IS NOT NULL)`).Scan(&existing); err != nil || existing {
			return ErrKey
		}
		for _, name := range []string{accounts, history, staging} {
			d, e := s.dir(false, name)
			if errors.Is(e, os.ErrNotExist) {
				continue
			}
			if e != nil {
				return ErrConflict
			}
			names, e := d.names()
			d.Close()
			if e != nil || len(names) != 0 {
				return ErrKey
			}
		}
		if k == nil {
			k = make([]byte, 32)
			if _, err = rand.Read(k); err != nil {
				return ErrKey
			}
			if err = root.write(master, k, 0600); err != nil {
				return ErrKey
			}
		}
		if len(k) != 32 {
			return ErrKey
		}
		s.keyID = digest(k)
		if _, err = s.db.Exec("UPDATE certificate_settings SET key_id=? WHERE id=1 AND key_id=''", s.keyID); err != nil {
			return err
		}
	}
	if len(k) != 32 || digest(k) != s.keyID {
		return ErrKey
	}
	for _, name := range []string{accounts, history, staging} {
		d, e := s.dir(true, name)
		if e != nil {
			return e
		}
		d.Close()
	}
	// Startup holds the platform storage locks. Verify and Rebind bypass this
	// path entirely. No request can yet be between SaveKey and its owner INSERT.
	if err = s.reapKeys(k); err != nil {
		return err
	}
	s.supportErr = s.probe()
	return nil
}

func (s *Store) Supported() error {
	if _, err := s.key(); err != nil {
		return err
	}
	if s.supportErr != nil {
		return ErrUnsupported
	}
	if s.Roots == nil && publicRoots().Equal(x509.NewCertPool()) {
		return ErrTrust
	}
	return nil
}

func (s *Store) key() ([]byte, error) {
	if err := s.Initialize(); err != nil {
		return nil, err
	}
	d, err := s.root()
	if err != nil {
		return nil, ErrKey
	}
	defer d.Close()
	k, err := d.read(master, 0600)
	if err != nil || len(k) != 32 || digest(k) != s.keyID {
		return nil, ErrKey
	}
	return k, nil
}

func (s *Store) Digest(data []byte) (string, error) {
	k, err := s.key()
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, k)
	h.Write([]byte("stackpier/certificate/request/v1\x00"))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func binding(k []byte, purpose, id string) (cipher.AEAD, []byte, []byte, error) {
	if purpose == "" || id == "" || strings.ContainsRune(purpose, 0) {
		return nil, nil, nil, ErrKey
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, nil, nil, ErrKey
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, nil, nil, ErrKey
	}
	header := []byte("SP1:" + digest(k) + ":")
	aad := []byte(string(header) + purpose + "\x00" + id)
	return aead, header, aad, nil
}

func (s *Store) Seal(purpose, id string, plaintext []byte) ([]byte, error) {
	k, err := s.key()
	if err != nil {
		return nil, err
	}
	a, header, aad, err := binding(k, purpose, id)
	if err != nil {
		return nil, err
	}
	return a.Seal(header, nil, plaintext, aad), nil
}

func (s *Store) Open(purpose, id string, ciphertext []byte) ([]byte, error) {
	k, err := s.key()
	if err != nil {
		return nil, err
	}
	return openSealed(k, purpose, id, ciphertext)
}

func openSealed(k []byte, purpose, id string, ciphertext []byte) ([]byte, error) {
	a, header, aad, err := binding(k, purpose, id)
	if err != nil || !bytes.HasPrefix(ciphertext, header) {
		return nil, ErrKey
	}
	p, err := a.Open(nil, nil, ciphertext[len(header):], aad)
	if err != nil {
		return nil, ErrKey
	}
	return p, nil
}

func keyArea(kind, id string) (string, error) {
	if !validID(id) {
		return "", ErrInvalid
	}
	switch kind {
	case "account":
		return accounts, nil
	case "order":
		return staging, nil
	default:
		return "", ErrInvalid
	}
}

const secretFile = "key.enc"

func (s *Store) SaveKey(kind, id string, key []byte) error {
	area, err := keyArea(kind, id)
	if err != nil || len(key) == 0 {
		return ErrInvalid
	}
	blob, err := s.Seal(kind, id, key)
	if err != nil {
		return err
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	parent, err := s.dir(false, area)
	if err != nil {
		return err
	}
	defer parent.Close()
	op, d, err := s.reserveKey(parent, kind, id, digest(blob))
	if err != nil {
		return err
	}
	err = d.write(secretFile, blob, 0600)
	d.Close()
	if err != nil {
		return err
	}
	if err = renameKey(parent, op.work(), id); err != nil {
		return err
	}
	if err = parent.sync(); err != nil {
		return err
	}
	return s.boundary("key_saved")
}

func (s *Store) LoadKey(kind, id string) ([]byte, error) {
	if err := s.Initialize(); err != nil {
		return nil, err
	}
	var expected, sum string
	if err := s.db.QueryRow("SELECT identity,digest FROM certificate_key_operations WHERE kind=? AND id=?", kind, id).Scan(&expected, &sum); err != nil {
		return nil, ErrKey
	}
	_, key, err := s.readKey(kind, id, expected, sum)
	return key, err
}

func (s *Store) readKey(kind, id, expected, sum string) (string, []byte, error) {
	area, err := keyArea(kind, id)
	if err != nil {
		return "", nil, err
	}
	parent, err := s.dir(false, area)
	if err != nil {
		return "", nil, ErrKey
	}
	defer parent.Close()
	d, err := parent.sub(id, false)
	if err != nil {
		return "", nil, ErrKey
	}
	defer d.Close()
	identity := parent.id + ":" + d.id
	if expected != "" && expected != identity {
		return "", nil, ErrConflict
	}
	b, err := d.read(secretFile, 0600)
	if err != nil || digest(b) != sum {
		return "", nil, ErrKey
	}
	key, err := s.Open(kind, id, b)
	return identity, key, err
}
