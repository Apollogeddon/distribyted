package config

import "gopkg.in/yaml.v3"

// Root is the main yaml config object
type Root struct {
	HTTPGlobal *HTTPGlobal    `yaml:"http"`
	WebDAV     *WebDAVGlobal  `yaml:"webdav"`
	Torrent    *TorrentGlobal `yaml:"torrent"`
	Fuse       *FuseGlobal    `yaml:"fuse"`
	Log        *Log           `yaml:"log"`

	Routes  []*Route  `yaml:"routes"`
	Servers []*Server `yaml:"servers"`
}

type Log struct {
	Debug      bool   `yaml:"debug"`
	MaxBackups int    `yaml:"max_backups"`
	MaxSize    int    `yaml:"max_size"`
	MaxAge     int    `yaml:"max_age"`
	Path       string `yaml:"path"`
}

const (
	DefaultLogMaxBackups = 2
	DefaultLogMaxSize    = 50 // MB
)

// UnmarshalYAML fills in what the log section leaves out. It's done here, not in AddDefaults, as
// 0 has a meaning of its own: every old file kept, and files of 100 MB.
func (l *Log) UnmarshalYAML(n *yaml.Node) error {
	type plain Log
	p := plain{MaxBackups: DefaultLogMaxBackups, MaxSize: DefaultLogMaxSize}
	if err := n.Decode(&p); err != nil {
		return err
	}
	*l = Log(p)
	return nil
}

type TorrentGlobal struct {
	ReadTimeout            int   `yaml:"read_timeout,omitempty"`
	ContinueWhenAddTimeout bool  `yaml:"continue_when_add_timeout,omitempty"`
	AddTimeout             int   `yaml:"add_timeout,omitempty"`
	GlobalCacheSize        int64 `yaml:"global_cache_size,omitempty"`
	// ArchiveExtractLimit is the largest .zip, .rar or .7z entry, in MB, extracted to a
	// temporary file to be read; -1 means no limit.
	ArchiveExtractLimit int64  `yaml:"archive_extract_limit,omitempty"`
	MetadataFolder      string `yaml:"metadata_folder,omitempty"`
	DisableIPv6         bool   `yaml:"disable_ipv6,omitempty"`
	DisableTCP          bool   `yaml:"disable_tcp,omitempty"`
	DisableUTP          bool   `yaml:"disable_utp,omitempty"`
	DisableUPnP         bool   `yaml:"disable_upnp,omitempty"`
	DisableDHT          bool   `yaml:"disable_dht,omitempty"`
	IP                  string `yaml:"ip,omitempty"`
	ListenPort          int    `yaml:"listen_port,omitempty"`
	Seed                bool   `yaml:"seed,omitempty"`
	MaxConnsPerTorrent  int    `yaml:"max_conns_per_torrent,omitempty"`
	// ResponsiveReads lets a read return as soon as its covering chunks have
	// arrived, instead of waiting for the whole piece to finish downloading
	// AND pass hash verification. Cuts time-to-first-byte, especially with
	// large piece lengths, at the cost of occasionally serving data from a
	// peer before its integrity has been confirmed. Off by default.
	ResponsiveReads bool `yaml:"responsive_reads,omitempty"`
	// ProtectedCachePercent is the share of global_cache_size kept for the first and last
	// megabytes of every file a player opens, which only other files' starts can evict; -1
	// turns it off. 10 by default.
	ProtectedCachePercent int64 `yaml:"protected_cache_percent,omitempty"`
	// ProbeReadahead downloads nothing ahead of a file's reads until they go on in order, as a
	// player's do, so a library app reading a file's headers costs only the pieces it reads.
	// Off by default.
	ProbeReadahead bool `yaml:"probe_readahead,omitempty"`
	// SaveFolders are the folders, and those under them, that torrents/setLocation may write a
	// torrent's files to. With none, it's refused.
	SaveFolders []string `yaml:"save_folders,omitempty"`
	// SaveAtOnce is how many torrents are saved to disk at a time; 3 by default.
	SaveAtOnce int `yaml:"save_at_once,omitempty"`
	// SaveSpaceLeft is how many MB saving leaves free on the disk: 1024 by default, and -1 for none.
	SaveSpaceLeft int64 `yaml:"save_space_left,omitempty"`
	// StreamsFirst has saving to disk wait for as long as anything is played, not only when what's played
	// runs short of data. Off by default.
	StreamsFirst bool `yaml:"streams_first,omitempty"`
	// DownloadLimit and UploadLimit are the most the client transfers, in KB a second. 0, the default, is no limit.
	DownloadLimit int64 `yaml:"download_limit,omitempty"`
	UploadLimit   int64 `yaml:"upload_limit,omitempty"`
	// SlowerDownloadLimit and SlowerUploadLimit take their place while slower speeds are on. 0 is the same as usual.
	SlowerDownloadLimit int64 `yaml:"slower_download_limit,omitempty"`
	SlowerUploadLimit   int64 `yaml:"slower_upload_limit,omitempty"`
	// SlowerHours turns slower speeds on and off by the clock, every day, such as "22:00-07:00".
	SlowerHours string `yaml:"slower_hours,omitempty"`
}

type WebDAVGlobal struct {
	Port int    `yaml:"port"`
	IP   string `yaml:"ip"`
	User string `yaml:"user"`
	Pass string `yaml:"pass"`
}

type HTTPGlobal struct {
	Port        int    `yaml:"port"`
	IP          string `yaml:"ip"`
	HTTPFS      bool   `yaml:"httpfs"`
	User        string `yaml:"user"`
	Pass        string `yaml:"pass"`
	DisableAuth bool   `yaml:"disable_auth,omitempty"`
	// Setup is whether the Setup page can change what this file doesn't set: change, the default, or view.
	Setup string `yaml:"setup,omitempty"`
	// Pprof exposes net/http/pprof under /debug/pprof, behind the same
	// session auth as the dashboard. Off by default: profiling endpoints
	// (especially /debug/pprof/profile, which blocks the server for the
	// requested CPU-profile duration) are a diagnostic tool, not something
	// to leave reachable by default. Useful for confirming goroutine/stack
	// growth during an investigation like the one that produced
	// internal/fs/torrent.go's readAtWrapper — see runtimeStatsLogger in
	// cmd/distribyted/main.go for a lighter-weight always-on signal of the
	// same thing.
	Pprof bool `yaml:"pprof,omitempty"`
}

type FuseGlobal struct {
	AllowOther bool   `yaml:"allow_other,omitempty"`
	Path       string `yaml:"path"`
}

type Route struct {
	Name          string     `yaml:"name"`
	Torrents      []*Torrent `yaml:"torrents"`
	TorrentFolder string     `yaml:"torrent_folder"`
	// PreviousNames are names the route had before. At a start, the torrents added to them,
	// and the links to files in them, are moved to this one.
	PreviousNames []string `yaml:"previous_names,omitempty"`
	// SaveFolder is where the files of every torrent that's added to the route from then on are
	// saved, in or under one of torrent.save_folders. With none, the route streams.
	SaveFolder string `yaml:"save_folder,omitempty"`
	// Archives is how the route shows a .zip, .rar or .7z: as a folder of what's in it
	// (ArchivesAsFolders, the default) or as the file it is (ArchivesAsFiles).
	Archives string `yaml:"archives,omitempty"`
}

// The values of Route.Archives.
const (
	ArchivesAsFolders = "folders"
	ArchivesAsFiles   = "files"
)

type Server struct {
	Name            string   `yaml:"name"`
	Path            string   `yaml:"path"`
	Trackers        []string `yaml:"trackers"`
	WatcherInterval int      `yaml:"watcher_interval,omitempty"`
}

type Torrent struct {
	MagnetURI   string `yaml:"magnet_uri,omitempty"`
	TorrentPath string `yaml:"torrent_path,omitempty"`
}

// DefaultProtectedCachePercent is the share of the piece cache kept for files' starts.
const DefaultProtectedCachePercent = 10

const (
	DefaultSaveAtOnce    = 3
	DefaultSaveSpaceLeft = 1024 // MB
)

func AddDefaults(r *Root) *Root {
	if r.Torrent == nil {
		r.Torrent = &TorrentGlobal{}
	}

	if r.Torrent.AddTimeout == 0 {
		r.Torrent.AddTimeout = 60
	}

	if r.Torrent.ReadTimeout == 0 {
		r.Torrent.ReadTimeout = 120
	}

	if r.Torrent.GlobalCacheSize == 0 {
		r.Torrent.GlobalCacheSize = 2048 // 2GB
	}

	if r.Torrent.ArchiveExtractLimit == 0 {
		r.Torrent.ArchiveExtractLimit = 4096 // 4GB
	}

	if r.Torrent.ProtectedCachePercent == 0 {
		r.Torrent.ProtectedCachePercent = DefaultProtectedCachePercent
	}

	if r.Torrent.MaxConnsPerTorrent == 0 {
		r.Torrent.MaxConnsPerTorrent = 25
	}

	if r.Torrent.SaveAtOnce == 0 {
		r.Torrent.SaveAtOnce = DefaultSaveAtOnce
	}

	if r.Torrent.SaveSpaceLeft == 0 {
		r.Torrent.SaveSpaceLeft = DefaultSaveSpaceLeft
	}

	if r.Torrent.MetadataFolder == "" {
		r.Torrent.MetadataFolder = metadataFolder
	}

	if r.Fuse != nil {
		if r.Fuse.Path == "" {
			r.Fuse.Path = mountFolder
		}
	}

	if r.HTTPGlobal == nil {
		r.HTTPGlobal = &HTTPGlobal{}
	}

	if r.HTTPGlobal.IP == "" {
		r.HTTPGlobal.IP = DefaultIP
	}

	if r.HTTPGlobal.Port == 0 {
		r.HTTPGlobal.Port = DefaultHTTPPort
	}

	// a missing webdav: section disables WebDAV, so it's only filled in when present
	if r.WebDAV != nil {
		if r.WebDAV.IP == "" {
			r.WebDAV.IP = DefaultIP
		}
		if r.WebDAV.Port == 0 {
			r.WebDAV.Port = DefaultWebDAVPort
		}
	}

	if r.Log == nil {
		r.Log = &Log{}
	}

	return r
}
