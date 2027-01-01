package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

// What http.setup can be.
const (
	// SetupChange lets the Setup page change what the configuration file doesn't set.
	SetupChange = "change"
	// SetupView has it show every setting and change none, so that all of them come from the file.
	SetupView = "view"
)

// savedName is the file in the metadata folder with what was set on the page, in the form of the configuration file.
const savedName = "settings.yaml"

type form int

const (
	aNumber form = iota
	aSwitch
	someHours
)

type setting struct {
	form form
	// least is the lowest number the page takes: 0 often stands for the default, which would be a surprise there.
	least int64
}

// changeable is what the page can change, by key. Logins, addresses, folders and routes aren't in it: a mistake there
// would lock the user out, or put files in the wrong place.
var changeable = map[string]setting{
	"torrent.download_limit":          {},
	"torrent.upload_limit":            {},
	"torrent.slower_download_limit":   {},
	"torrent.slower_upload_limit":     {},
	"torrent.slower_hours":            {form: someHours},
	"torrent.seed":                    {form: aSwitch},
	"torrent.max_conns_per_torrent":   {least: 1},
	"torrent.streams_first":           {form: aSwitch},
	"torrent.save_at_once":            {least: 1},
	"torrent.save_space_left":         {least: -1},
	"torrent.add_timeout":             {least: 1},
	"torrent.read_timeout":            {least: 1},
	"torrent.responsive_reads":        {form: aSwitch},
	"torrent.global_cache_size":       {least: -1},
	"torrent.protected_cache_percent": {least: -1},
	"torrent.probe_readahead":         {form: aSwitch},
	"torrent.archive_extract_limit":   {least: -1},
	"torrent.disable_tcp":             {form: aSwitch},
	"torrent.disable_utp":             {form: aSwitch},
	"torrent.disable_dht":             {form: aSwitch},
	"torrent.disable_ipv6":            {form: aSwitch},
	"torrent.disable_upnp":            {form: aSwitch},
	"log.debug":                       {form: aSwitch},
	"log.max_size":                    {least: 1},
	"log.max_backups":                 {},
	"log.max_age":                     {},
}

// maxNumber is more than any of them needs, a terabyte a second for a speed limit, and little enough to be counted in bytes.
const maxNumber = 1 << 30

// ErrFixed is for a setting that only the configuration file can change.
var ErrFixed = errors.New("this is set in the configuration file")

// settings is what the configuration was read from.
type settings struct {
	path  string // where the page's are saved
	file  []byte
	saved map[string]string // by key
	fixed map[string]bool   // those the file sets
	view  bool
	// unread is why some of what was saved can't be read.
	unread error
}

// Of is a handler for a configuration that came from no file, so nothing of it can be changed.
func Of(conf *Root) *Handler {
	return &Handler{started: conf, now: conf, settings: settings{view: true}}
}

// readSettings finds what the file sets, and what was set on the page, unless the file says that nothing may be there.
//
//nolint:nilerr // what can't be read of the page's is left out, and told of by keepWhatFits
func readSettings(file []byte, conf *Root) (settings, error) {
	s := settings{
		path: filepath.Join(conf.Torrent.MetadataFolder, savedName), file: file,
		fixed: map[string]bool{}, view: conf.HTTPGlobal.Setup == SetupView,
	}
	var groups map[string]any
	if err := yaml.Unmarshal(file, &groups); err != nil {
		return s, fmt.Errorf("error parsing configuration file: %w", err)
	}
	for group, in := range groups {
		if in, ok := in.(map[string]any); ok {
			for name := range in {
				s.fixed[group+"."+name] = true
			}
		}
	}
	if s.view {
		return s, nil
	}
	b, err := os.ReadFile(s.path)
	// a metadata folder that isn't one is reported when it's used
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return s, nil
	}
	var saved map[string]yaml.Node
	if err == nil {
		err = yaml.Unmarshal(b, &saved)
	}
	s.unread = err
	s.saved = map[string]string{}
	for group, node := range saved {
		var in map[string]string
		if err := node.Decode(&in); err != nil {
			s.unread = errors.Join(s.unread, fmt.Errorf("%s: %w", group, err))
		}
		for name, value := range in {
			s.saved[group+"."+name] = value
		}
	}
	return s, nil
}

// keepWhatFits leaves out the saved settings that can't be used, such as those of a later version, and says why. One
// that no longer fits mustn't cost the others.
func (s *settings) keepWhatFits() error {
	errs := []error{s.unread}
	for _, key := range slices.Sorted(maps.Keys(s.saved)) {
		one := *s
		one.saved = map[string]string{key: s.saved[key]}
		conf, err := one.build()
		if err == nil {
			err = validateNumbers(conf)
		}
		if err != nil {
			errs = append(errs, err)
			delete(s.saved, key)
		}
	}
	s.unread = nil
	return errors.Join(errs...)
}

// setAside copies the saved settings, as the next change writes over what couldn't be used of them.
func (s *settings) setAside() {
	b, err := os.ReadFile(s.path)
	if err == nil {
		err = WriteWhole(s.path+".old", b)
	}
	if err != nil {
		log.Warn().Err(err).Str("path", s.path).Msg("can't copy what was set on the Setup page")
	}
}

// build reads the file with the saved settings that it doesn't set put in it. They're put in as YAML, rather than
// the file's being written anew, which would change values such as a login of 0123.
func (s settings) build() (*Root, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(s.file, &doc); err != nil {
		return nil, err
	}
	root := &yaml.Node{Kind: yaml.MappingNode}
	if len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
		root = doc.Content[0]
	}
	for key, value := range s.saved {
		c, ok := changeable[key]
		if !ok {
			return nil, fmt.Errorf("%s: %q isn't a setting of the page", savedName, key)
		}
		if s.fixed[key] {
			continue
		}
		if err := c.check(value); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", savedName, key, err)
		}
		group, name, _ := strings.Cut(key, ".")
		node := &yaml.Node{Kind: yaml.ScalarNode, Value: value}
		if c.form == someHours {
			node.Style = yaml.DoubleQuotedStyle
		}
		in := groupIn(root, group)
		in.Content = append(in.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, node)
	}
	conf := &Root{}
	if err := root.Decode(conf); err != nil {
		return nil, err
	}
	conf = AddDefaults(conf)
	if t := conf.Torrent; t.DisableTCP && t.DisableUTP {
		// the page can't turn off the only one the file leaves
		t.DisableTCP, t.DisableUTP = s.fixed["torrent.disable_tcp"], s.fixed["torrent.disable_utp"]
	}
	return conf, nil
}

// groupIn is the mapping of a group of settings, which is added when there's none.
func groupIn(root *yaml.Node, group string) *yaml.Node {
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != group {
			continue
		}
		in := root.Content[i+1]
		if in.Kind != yaml.MappingNode {
			was := in
			in = &yaml.Node{Kind: yaml.MappingNode}
			if was.Kind == yaml.AliasNode {
				in.Content = append(in.Content, was.Alias.Content...)
			} else {
				noLogDefaults(group, in)
			}
			root.Content[i+1] = in
		}
		return in
	}
	in := &yaml.Node{Kind: yaml.MappingNode}
	noLogDefaults(group, in)
	root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: group}, in)
	return in
}

// noLogDefaults is for a log section that wasn't there, or was empty. One has defaults that no section doesn't, and
// adding one setting mustn't bring the rest.
func noLogDefaults(group string, in *yaml.Node) {
	if group == "log" {
		for _, name := range []string{"max_size", "max_backups"} {
			in.Content = append(in.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, &yaml.Node{Kind: yaml.ScalarNode, Value: "0"})
		}
	}
}

func (c setting) check(value string) error {
	switch c.form {
	case aSwitch:
		if value != "true" && value != "false" {
			return fmt.Errorf("%q is neither true nor false", value)
		}
	case someHours:
		_, err := ParseHours(value)
		return err
	default:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return fmt.Errorf("%q isn't a whole number", value)
		}
		if n < c.least {
			return fmt.Errorf("the lowest it can be is %d", c.least)
		}
		if n > maxNumber {
			return fmt.Errorf("the highest it can be is %d", maxNumber)
		}
		if n == 0 && c.least < 0 {
			return errors.New("0 isn't taken, as it stands for the usual: use -1 for none")
		}
	}
	return nil
}

// Now is the configuration with what was changed since the start. It isn't to be changed.
func (c *Handler) Now() *Root {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Fixed reports whether the page can't change a setting, such as "torrent.seed".
func (c *Handler) Fixed(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fixedLocked(key)
}

func (c *Handler) fixedLocked(key string) bool {
	_, ok := changeable[key]
	return !ok || c.view || c.fixed[key]
}

// Started is the configuration at the start, for telling what waits for the next one.
func (c *Handler) Started() *Root {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started
}

// OnChange has f told of the configuration whenever it's changed.
func (c *Handler) OnChange(f func(*Root)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onChange = f
}

// SettingError is a setting that can't be what it was to be changed to.
type SettingError struct {
	Key string
	Err error
}

func (e *SettingError) Error() string { return e.Key + ": " + e.Err.Error() }
func (e *SettingError) Unwrap() error { return e.Err }

// Change changes settings, by key, and saves them in the metadata folder for the next start. It changes none when one
// of them can't be.
func (c *Handler) Change(changes map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.settings
	next.saved = maps.Clone(c.saved)
	if next.saved == nil {
		next.saved = map[string]string{}
	}
	for key, value := range changes {
		if c.fixedLocked(key) {
			return &SettingError{key, ErrFixed}
		}
		value = strings.TrimSpace(value)
		if err := changeable[key].check(value); err != nil {
			return &SettingError{key, err}
		}
		next.saved[key] = value
	}
	conf, err := next.build()
	if err == nil {
		err = validateNumbers(conf)
	}
	if err == nil {
		err = next.save()
	}
	if err != nil {
		return err
	}
	c.settings, c.now = next, conf
	if c.onChange != nil {
		c.onChange(conf)
	}
	return nil
}

func (s settings) save() error {
	groups := map[string]map[string]*yaml.Node{}
	for key, value := range s.saved {
		group, name, _ := strings.Cut(key, ".")
		if groups[group] == nil {
			groups[group] = map[string]*yaml.Node{}
		}
		node := &yaml.Node{Kind: yaml.ScalarNode, Value: value}
		if changeable[key].form == someHours {
			node.Style = yaml.DoubleQuotedStyle
		}
		groups[group][name] = node
	}
	b, err := yaml.Marshal(groups)
	if err != nil {
		return err
	}
	b = append([]byte("# What was set on the Setup page. The configuration file wins over it.\n"), b...)
	if err := WriteWhole(s.path, b); err != nil {
		return fmt.Errorf("saving the settings: %w", err)
	}
	return nil
}

// WriteWhole writes a file all at once or not at all, as half of one would lose the rest. It's on the disk before it
// takes the other's place: after a power cut there could be an empty one otherwise.
func WriteWhole(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	part := path + ".part"
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(part, path)
}
