package config

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
)

// Validate rejects configurations that would silently run unauthenticated.
// It must be called after AddDefaults.
func Validate(r *Root) error {
	if r.HTTPGlobal != nil && !r.HTTPGlobal.DisableAuth {
		if r.HTTPGlobal.User == "" || r.HTTPGlobal.Pass == "" {
			return errors.New("http.user and http.pass must be set (or set http.disable_auth: true to run the web interface and API unauthenticated)")
		}
	}

	if r.WebDAV != nil {
		if r.WebDAV.User == "" || r.WebDAV.Pass == "" {
			return errors.New("webdav.user and webdav.pass must be set; remove the webdav: section to disable WebDAV")
		}
	}

	if r.HTTPGlobal != nil {
		warnDefaultCredentials("http", !r.HTTPGlobal.DisableAuth, r.HTTPGlobal.User, r.HTTPGlobal.Pass)
	}
	if r.WebDAV != nil {
		warnDefaultCredentials("webdav", true, r.WebDAV.User, r.WebDAV.Pass)
	}

	for _, rt := range r.Routes {
		if err := ValidateRouteName(rt.Name); err != nil {
			return err
		}
	}
	if err := validatePreviousNames(r.Routes); err != nil {
		return err
	}

	return errors.Join(validateNumbers(r), validateSaveFolders(r), validateArchives(r.Routes))
}

// validateSaveFolders rejects a route that saves to a folder torrents can't be saved to.
func validateSaveFolders(r *Root) error {
	var errs []error
	for _, rt := range r.Routes {
		if rt.SaveFolder == "" {
			continue
		}
		in := r.Torrent != nil && filepath.IsAbs(rt.SaveFolder) && slices.ContainsFunc(r.Torrent.SaveFolders, func(f string) bool {
			rel, err := filepath.Rel(f, rt.SaveFolder)
			return err == nil && filepath.IsLocal(rel)
		})
		if !in {
			errs = append(errs, fmt.Errorf("routes %q: save_folder %q isn't in any folder of torrent.save_folders", rt.Name, rt.SaveFolder))
		}
	}
	return errors.Join(errs...)
}

func validateArchives(routes []*Route) error {
	var errs []error
	for _, rt := range routes {
		switch rt.Archives {
		case "", ArchivesAsFolders, ArchivesAsFiles:
		default:
			errs = append(errs, fmt.Errorf("routes %q: archives %q: use folders or files", rt.Name, rt.Archives))
		}
	}
	return errors.Join(errs...)
}

// RoutesWithArchivesAsFiles are the names of the routes that show archives as files.
func RoutesWithArchivesAsFiles(routes []*Route) []string {
	var out []string
	for _, rt := range routes {
		if rt.Archives == ArchivesAsFiles {
			out = append(out, rt.Name)
		}
	}
	return out
}

// SaveFolders is where each route that saves its torrents to disk does, by route.
func SaveFolders(routes []*Route) map[string]string {
	out := map[string]string{}
	for _, rt := range routes {
		if rt.SaveFolder != "" {
			out[rt.Name] = filepath.Clean(rt.SaveFolder)
		}
	}
	return out
}

// validateNumbers rejects ports, timeouts and sizes out of range, and a torrent.ip that isn't one. 0 means the
// default for each; a negative timeout would fail every read or add at once, and a negative
// watcher interval stops the watcher with a panic.
func validateNumbers(r *Root) error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	port := func(section string, port int) {
		check(port >= 0 && port <= 65535, "%s.port %d is not a port (1-65535)", section, port)
	}
	if h := r.HTTPGlobal; h != nil {
		port("http", h.Port)
		check(h.Setup == "" || h.Setup == SetupChange || h.Setup == SetupView, "http.setup %q: use change or view", h.Setup)
	}
	if w := r.WebDAV; w != nil {
		port("webdav", w.Port)
	}
	if t := r.Torrent; t != nil {
		check(t.ReadTimeout >= 0, "torrent.read_timeout %d is negative", t.ReadTimeout)
		check(t.AddTimeout >= 0, "torrent.add_timeout %d is negative", t.AddTimeout)
		check(t.GlobalCacheSize >= -1, "torrent.global_cache_size %d: use -1 for no limit", t.GlobalCacheSize)
		check(t.ArchiveExtractLimit >= -1, "torrent.archive_extract_limit %d: use -1 for no limit", t.ArchiveExtractLimit)
		check(t.ListenPort >= -1 && t.ListenPort <= 65535, "torrent.listen_port %d is not a port (-1 for any)", t.ListenPort)
		check(t.ProtectedCachePercent >= -1 && t.ProtectedCachePercent <= 90,
			"torrent.protected_cache_percent %d: use 1 to 90, or -1 to turn it off", t.ProtectedCachePercent)
		check(t.MaxConnsPerTorrent >= 0, "torrent.max_conns_per_torrent %d is negative", t.MaxConnsPerTorrent)
		check(t.SaveAtOnce >= 0, "torrent.save_at_once %d is negative", t.SaveAtOnce)
		check(t.SaveSpaceLeft >= -1, "torrent.save_space_left %d: use -1 to leave none", t.SaveSpaceLeft)
		for _, l := range []struct {
			name string
			kb   int64
		}{
			{"download_limit", t.DownloadLimit},
			{"upload_limit", t.UploadLimit},
			{"slower_download_limit", t.SlowerDownloadLimit},
			{"slower_upload_limit", t.SlowerUploadLimit},
		} {
			check(l.kb >= 0 && l.kb <= maxNumber, "torrent.%s %d: use KB a second, or 0 for no limit", l.name, l.kb)
		}
		if _, err := ParseHours(t.SlowerHours); err != nil {
			errs = append(errs, fmt.Errorf("torrent.slower_hours: %w", err))
		}
		for _, f := range t.SaveFolders {
			check(filepath.IsAbs(f), "torrent.save_folders: %q isn't an absolute path", f)
		}
		check(t.IP == "" || net.ParseIP(t.IP) != nil, "torrent.ip %q is not an IP address", t.IP)
	}
	if l := r.Log; l != nil {
		check(l.MaxBackups >= 0 && l.MaxSize >= 0 && l.MaxAge >= 0, "log.max_backups, max_size and max_age can't be negative")
	}
	for _, s := range r.Servers {
		check(s.WatcherInterval >= 0, "servers %q: watcher_interval %d is negative", s.Name, s.WatcherInterval)
	}
	return errors.Join(errs...)
}

// ValidateRouteName rejects route names that aren't a single path segment. A route name
// becomes a folder at the root of the mount and part of a database key, so "." or ".."
// would mount over the root and a "/" would reach into other keys.
func ValidateRouteName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid route name %q", name)
	}
	if strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("invalid route name %q: it can't contain / or \\", name)
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("invalid route name %q: it can't contain control characters", name)
		}
	}
	return nil
}

// validatePreviousNames rejects a previous name that's a route's name now, or that two
// routes both had: either would move a route's torrents and links to the wrong one.
func validatePreviousNames(routes []*Route) error {
	current := make(map[string]bool, len(routes))
	for _, rt := range routes {
		current[rt.Name] = true
	}
	claimed := make(map[string]string)
	for _, rt := range routes {
		for _, prev := range rt.PreviousNames {
			if err := ValidateRouteName(prev); err != nil {
				return fmt.Errorf("routes %q: previous_names: %w", rt.Name, err)
			}
			if current[prev] {
				return fmt.Errorf("routes %q: previous name %q is a route's name now", rt.Name, prev)
			}
			if other, ok := claimed[prev]; ok {
				return fmt.Errorf("routes %q and %q both list %q in previous_names", other, rt.Name, prev)
			}
			claimed[prev] = rt.Name
		}
	}
	return nil
}

// warnDefaultCredentials flags the admin/admin login that older config templates shipped
// with. It isn't rejected, so existing setups keep starting.
func warnDefaultCredentials(section string, enabled bool, user, pass string) {
	if enabled && user == "admin" && pass == "admin" {
		log.Warn().Str("section", section).Msg("the login is still admin/admin; change " + section + ".pass in the configuration file")
	}
}

// Exposed lists the sections (http, webdav) listening beyond this machine: their logins
// travel in plain HTTP. Configurations written before 127.0.0.1 became the default name
// 0.0.0.0, so an upgrade keeps them listening on every address.
func Exposed(r *Root) []string {
	var exposed []string
	beyond := func(ip string) bool {
		if ip == "" || ip == "localhost" {
			return false
		}
		parsed := net.ParseIP(ip)
		return parsed == nil || !parsed.IsLoopback()
	}
	if r.HTTPGlobal != nil && beyond(r.HTTPGlobal.IP) {
		exposed = append(exposed, "http")
	}
	if r.WebDAV != nil && beyond(r.WebDAV.IP) {
		exposed = append(exposed, "webdav")
	}
	return exposed
}
