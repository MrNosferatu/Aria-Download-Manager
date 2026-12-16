package aria2

import (
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Status is one tell* reply (the StatusKeys). aria2 sends numbers and
// booleans as strings; a missing or unreadable one reads 0 or false.
type Status struct {
	GID             string
	Status          string // "unknown" when missing
	TotalLength     int64
	CompletedLength int64
	UploadLength    int64
	DownloadSpeed   int64
	UploadSpeed     int64
	Connections     int64
	NumSeeders      int64
	Seeder          bool
	Dir             string
	Files           []File
	// Torrent: the reply has a bittorrent section. TorrentName is its
	// info.name, "" when it has none.
	Torrent        bool
	TorrentName    string
	InfoHash       string
	ErrorCode      *string
	ErrorMessage   *string
	Following      *string
	FollowedBy     []string
	NumPieces      int64
	PieceLength    int64
	VerifiedLength int64
	VerifyPending  bool // verifyIntegrityPending
}

// File is one of a download's files.
type File struct {
	Path string   // "" when unset
	URIs []string // each "" when unset
}

func num(v any) int64 { return pyx.IntOr(v, 0) }

func text(v any) string {
	if !pyx.Truthy(v) {
		return ""
	}
	return pyx.Str(v)
}

func optText(v any) *string {
	if v == nil {
		return nil
	}
	s := pyx.Str(v)
	return &s
}

// ParseStatus reads a tell* reply.
func ParseStatus(m map[string]any) *Status {
	s := &Status{
		GID:             pyx.StrOr(m["gid"], ""),
		Status:          pyx.StrOr(m["status"], "unknown"),
		TotalLength:     num(m["totalLength"]),
		CompletedLength: num(m["completedLength"]),
		UploadLength:    num(m["uploadLength"]),
		DownloadSpeed:   num(m["downloadSpeed"]),
		UploadSpeed:     num(m["uploadSpeed"]),
		Connections:     num(m["connections"]),
		NumSeeders:      num(m["numSeeders"]),
		Seeder:          m["seeder"] == "true",
		Dir:             pyx.StrOr(m["dir"], ""),
		Torrent:         pyx.Truthy(m["bittorrent"]),
		TorrentName:     text(pyx.M(pyx.M(m["bittorrent"])["info"])["name"]),
		InfoHash:        pyx.S(m["infoHash"]),
		ErrorCode:       optText(m["errorCode"]),
		ErrorMessage:    optText(m["errorMessage"]),
		Following:       optText(m["following"]),
		FollowedBy:      []string{},
		NumPieces:       num(m["numPieces"]),
		PieceLength:     num(m["pieceLength"]),
		VerifiedLength:  num(m["verifiedLength"]),
		VerifyPending:   m["verifyIntegrityPending"] == "true",
	}
	for _, f := range pyx.L(m["files"]) {
		fm := pyx.M(f)
		file := File{Path: text(fm["path"]), URIs: []string{}}
		for _, u := range pyx.L(fm["uris"]) {
			file.URIs = append(file.URIs, text(pyx.M(u)["uri"]))
		}
		s.Files = append(s.Files, file)
	}
	for _, g := range pyx.L(m["followedBy"]) {
		s.FollowedBy = append(s.FollowedBy, pyx.Str(g))
	}
	return s
}

// Path is the first file's path, "" when unset.
func (s *Status) Path() string {
	if len(s.Files) > 0 {
		return s.Files[0].Path
	}
	return ""
}

// FirstURI is the first URI of any file, "" when none.
func (s *Status) FirstURI() string {
	for _, f := range s.Files {
		for _, u := range f.URIs {
			if u != "" {
				return u
			}
		}
	}
	return ""
}
