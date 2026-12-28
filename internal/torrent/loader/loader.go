package loader

import "time"

type Loader interface {
	ListMagnets() (map[string][]string, error)
	ListTorrentPaths() (map[string][]string, error)
}

type LoaderAdder interface {
	Loader

	RemoveFromHash(r, h string) (bool, error)
	AddMagnet(r, m string) error
	// RoutesOf lists the routes a torrent is stored in, by its hex hash.
	RoutesOf(h string) ([]string, error)

	AddLink(oldpath, newpath string) error
	RemoveLink(path string) error
	ListLinks() (map[string]string, error)
	// GetLink returns the value of the link record at newpath, and whether there is one.
	GetLink(newpath string) (string, bool, error)

	// SaveInfo keeps a torrent's info dictionary, so that re-adding it, as every start
	// does, needn't wait for a peer to send it. LoadInfo returns it, and ForgetInfo drops
	// it once the torrent is gone from every route. Hashes are hex v1 info hashes.
	SaveInfo(hash string, info []byte) error
	LoadInfo(hash string) ([]byte, bool)
	ForgetInfo(hash string) error

	// SavePeers keeps the addresses of a torrent's peers that sent it data, to try first
	// when it next needs peers. LoadPeers returns them, and ForgetPeers drops them.
	SavePeers(hash string, addrs []string) error
	LoadPeers(hash string) []string
	ForgetPeers(hash string) error

	// SaveUnlisted keeps the paths of a torrent's files that its folders leave out.
	// LoadUnlisted returns them, and ForgetUnlisted drops them.
	SaveUnlisted(hash string, paths []string) error
	LoadUnlisted(hash string) ([]string, error)
	ForgetUnlisted(hash string) error

	// SaveAdded keeps when a torrent was added, which nothing else remembers over a restart.
	// ListAdded returns them all by hash, and ForgetAdded drops one.
	SaveAdded(hash string, at time.Time) error
	ListAdded() (map[string]time.Time, error)
	ForgetAdded(hash string) error

	// SaveKeep keeps how far writing a torrent's files to disk has got (torrents/setLocation).
	// ListKeeps returns them all by hash, and ForgetKeep drops one.
	SaveKeep(hash string, record []byte) error
	ListKeeps() (map[string][]byte, error)
	ForgetKeep(hash string) error

	// SavedHashes lists the torrents something is saved for, so that what's kept for a
	// torrent no longer loaded from anywhere can be forgotten.
	SavedHashes() ([]string, error)
}
