package config

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/Apollogeddon/distribyted/web"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

// Handler reads the configuration file, and keeps what's changed on the Setup page (Change).
type Handler struct {
	p string

	mu sync.Mutex
	settings
	// started is the configuration at the start, and now is it with what was changed since
	started, now *Root
	onChange     func(*Root)
}

func NewHandler(path string) *Handler {
	return &Handler{p: path}
}

// generateRandomPassword mirrors the session-ID generation in
// internal/http/auth.go's sessionStore.create().
func generateRandomPassword() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (c *Handler) createFromTemplateFile() ([]byte, error) {
	t, err := web.Templates.Open("templates/config_template.yaml")
	if err != nil {
		return nil, err
	}
	defer func() { _ = t.Close() }()

	tb, err := io.ReadAll(t)
	if err != nil {
		return nil, err
	}

	pass, err := generateRandomPassword()
	if err != nil {
		return nil, fmt.Errorf("error generating default password: %w", err)
	}
	tb = bytes.ReplaceAll(tb, []byte("pass: admin"), []byte("pass: "+pass))
	// the password goes only into the config file, which is readable by its owner alone;
	// console output often ends up in container or system logs
	log.Warn().Str("path", c.p).Msg("generated a random password for the web interface and WebDAV on first run; it is in the configuration file")

	if err := os.MkdirAll(filepath.Dir(c.p), 0o750); err != nil {
		return nil, fmt.Errorf("error creating path for configuration file: %s, %w", c.p, err)
	}
	return tb, os.WriteFile(c.p, tb, 0o600)
}

func (c *Handler) GetRaw() ([]byte, error) {
	f, err := os.ReadFile(c.p)
	if os.IsNotExist(err) {
		log.Info().Str("path", c.p).Msg("configuration file does not exist, creating from template file")
		return c.createFromTemplateFile()
	}

	if err != nil {
		return nil, fmt.Errorf("error reading configuration file: %w", err)
	}

	return f, nil
}

// Get reads the configuration: the file over what was set on the Setup page, and both over the defaults.
func (c *Handler) Get() (*Root, error) {
	b, err := c.GetRaw()
	if err != nil {
		return nil, err
	}

	conf := &Root{}
	if err := yaml.Unmarshal(b, conf); err != nil {
		return nil, fmt.Errorf("error parsing configuration file: %w", err)
	}

	conf = AddDefaults(conf)

	set, err := readSettings(b, conf)
	if err != nil {
		return nil, err
	}
	// a file that's wrong itself is turned down by Validate
	if validateNumbers(conf) == nil {
		if err := set.keepWhatFits(); err != nil {
			log.Warn().Err(err).Str("path", set.path).Msg("some of what was set on the Setup page can't be used, and was left out")
			set.setAside()
		}
		if len(set.saved) > 0 {
			if conf, err = set.build(); err != nil {
				return nil, err
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.settings, c.started, c.now = set, conf, conf
	return conf, nil
}
