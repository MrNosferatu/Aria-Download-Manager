package state

import (
	"encoding/json"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Engines.
const (
	EngineAria2  = "aria2"
	EngineQBit   = "qbittorrent"
	EngineRemote = "remote"
)

// Statuses (aria2's words; the other engines map theirs onto them).
const (
	StatusActive   = "active"
	StatusWaiting  = "waiting"
	StatusPaused   = "paused"
	StatusError    = "error"
	StatusComplete = "complete"
	StatusRemoved  = "removed"
)

// Row is one download as the API sends it (state.downloads[]), from aria2,
// qBittorrent or the phone. MarshalJSON writes exactly the keys the
// front-ends have always read: which ones depends on the engine and on what
// the poller and its observers have filled in (testdata/rows-*.json).
type Row struct {
	GID    string // aria2's gid, "qb-<hash>" or "rm-<job>"
	Engine string
	Status string
	Name   string

	IsMetadata bool // a magnet still fetching its torrent
	IsTorrent  bool
	Seeder     bool // finished and sharing (still "active")

	Total, Completed, Uploaded int64
	Progress                   float64 // percent, 0..100

	DownloadSpeed, UploadSpeed int64
	Connections, NumSeeders    int64
	NumFiles                   int
	NumPieces, PieceLength     int64

	Dir, Path, FirstURI, InfoHash string
	ETA                           *int64 // seconds; nil while unknown

	ErrorCode, ErrorMessage *string
	Following               *string
	FollowedBy              []string

	// Aria2 is aria2's own (left out for the other engines).
	Aria2 *Aria2Info
	// QBit is qBittorrent's own.
	QBit *QBitInfo
	// Device and Job are a phone download's.
	Device *RemoteDevice
	Job    *RemoteJob

	// Filled in by the poller.
	Speed         int64  // the one speed shown (ShownSpeed)
	Measured      bool   // speed measured here (not the phone's)
	MeasuredSpeed *int64 // from bytes written, once measured
	QueuePosition *int64 // waiting ones
	FileExists    *bool  // finished ones with a path
	SessionHeld   bool   // halted by the session pause

	// Filled in by the timeline.
	AddedAt    *float64
	FinishedAt *float64 // with AddedAt; nil until it finishes
}

// Aria2Info is what only aria2 reports.
type Aria2Info struct {
	VerifiedLength int64
	VerifyPending  bool
}

// QBitInfo is what only qBittorrent reports.
type QBitInfo struct {
	DownloadOnly   bool   `json:"downloadOnly"`
	Sequential     bool   `json:"sequential"`
	FirstLastPiece bool   `json:"firstLastPiece"`
	State          string `json:"qbState"`
	AddedOn        *int64 `json:"addedOn"`     // unix seconds
	CompletedOn    *int64 `json:"completedOn"` // unix seconds
}

// RemoteDevice is the phone a download runs on.
type RemoteDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Link string `json:"link"`
}

// RemoteJob is a phone download's own state.
type RemoteJob struct {
	Stage   string `json:"stage"`
	Folder  string `json:"folder"`
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	AddedBy string `json:"addedBy"`
	Mine    bool   `json:"mine"`
	Copied  bool   `json:"copied"`
	Copying bool   `json:"copying"`
	CanCopy bool   `json:"canCopy"`
}

// Is: has this status.
func (r *Row) Is(status string) bool { return r.Status == status }

// Downloading: active and not seeding.
func (r *Row) Downloading() bool { return r.Status == StatusActive && !r.Seeder }

// Live: running, queued or paused.
func (r *Row) Live() bool {
	return r.Status == StatusActive || r.Status == StatusWaiting || r.Status == StatusPaused
}

// Final: complete, failed or removed.
func (r *Row) Final() bool {
	return r.Status == StatusComplete || r.Status == StatusError || r.Status == StatusRemoved
}

// Left is the bytes still to fetch.
func (r *Row) Left() int64 { return max(0, r.Total-r.Completed) }

// Message is the error message, or "".
func (r *Row) Message() string { return deref(r.ErrorMessage) }

// Code is the error code, or "".
func (r *Row) Code() string { return deref(r.ErrorCode) }

// SetETA sets the ETA in seconds (nil: unknown).
func (r *Row) SetETA(seconds int64) { r.ETA = &seconds }

// Copy is a shallow copy (the sub-structs shared).
func (r *Row) Copy() *Row { c := *r; return &c }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// Ptr is a pointer to v.
func Ptr[T any](v T) *T { return &v }

func orNull[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// Map is the row as the API sends it.
func (r *Row) Map() map[string]any {
	followedBy := r.FollowedBy
	if followedBy == nil {
		followedBy = []string{}
	}
	m := map[string]any{
		"gid": r.GID, "engine": r.Engine, "status": r.Status, "name": r.Name,
		"isMetadata": r.IsMetadata, "isTorrent": r.IsTorrent, "seeder": r.Seeder,
		"total": r.Total, "completed": r.Completed, "uploaded": r.Uploaded, "progress": r.Progress,
		"downloadSpeed": r.DownloadSpeed, "uploadSpeed": r.UploadSpeed,
		"connections": r.Connections, "numSeeders": r.NumSeeders, "numFiles": r.NumFiles,
		"numPieces": r.NumPieces, "pieceLength": r.PieceLength,
		"dir": r.Dir, "path": r.Path, "firstUri": r.FirstURI, "infoHash": r.InfoHash,
		"eta": orNull(r.ETA), "errorCode": orNull(r.ErrorCode), "errorMessage": orNull(r.ErrorMessage),
		"following": orNull(r.Following), "followedBy": followedBy,
		"speed": r.Speed,
	}
	if r.Aria2 != nil {
		m["verifiedLength"] = r.Aria2.VerifiedLength
		m["verifyPending"] = r.Aria2.VerifyPending
	}
	if q := r.QBit; q != nil {
		m["downloadOnly"], m["sequential"], m["firstLastPiece"] = q.DownloadOnly, q.Sequential, q.FirstLastPiece
		m["qbState"], m["addedOn"], m["completedOn"] = q.State, orNull(q.AddedOn), orNull(q.CompletedOn)
	}
	if r.Device != nil {
		m["device"] = r.Device
	}
	if r.Job != nil {
		m["remote"] = r.Job
	}
	if r.Measured {
		m["measuredSpeed"] = orNull(r.MeasuredSpeed)
	}
	if r.QueuePosition != nil {
		m["queuePosition"] = *r.QueuePosition
	}
	if r.FileExists != nil {
		m["fileExists"] = *r.FileExists
	}
	if r.SessionHeld {
		m["sessionHeld"] = true
	}
	if r.AddedAt != nil {
		m["addedAt"] = *r.AddedAt
		m["finishedAt"] = orNull(r.FinishedAt)
	}
	return m
}

// MarshalJSON sends Map.
func (r *Row) MarshalJSON() ([]byte, error) { return json.Marshal(r.Map()) }

// FromMap reads a row back from its API form (Map, or JSON decoded); keys it
// lacks stay unset. For tests and fixtures.
func FromMap(m map[string]any) *Row {
	str := func(k string) string { return pyx.StrOr(m[k], "") }
	n := func(k string) int64 { return pyx.IntOr(m[k], 0) }
	optS := func(k string) *string {
		if v, ok := m[k]; ok && v != nil {
			return Ptr(pyx.Str(v))
		}
		return nil
	}
	optN := func(k string) *int64 {
		if v, ok := m[k]; ok && v != nil {
			return Ptr(pyx.IntOr(v, 0))
		}
		return nil
	}
	r := &Row{
		GID: str("gid"), Engine: str("engine"), Status: str("status"), Name: str("name"),
		IsMetadata: pyx.Truthy(m["isMetadata"]), IsTorrent: pyx.Truthy(m["isTorrent"]), Seeder: pyx.Truthy(m["seeder"]),
		Total: n("total"), Completed: n("completed"), Uploaded: n("uploaded"), Progress: pyx.FloatOr(m["progress"], 0),
		DownloadSpeed: n("downloadSpeed"), UploadSpeed: n("uploadSpeed"), Connections: n("connections"),
		NumSeeders: n("numSeeders"), NumFiles: int(n("numFiles")), NumPieces: n("numPieces"), PieceLength: n("pieceLength"),
		Dir: str("dir"), Path: str("path"), FirstURI: str("firstUri"), InfoHash: str("infoHash"),
		ETA: optN("eta"), ErrorCode: optS("errorCode"), ErrorMessage: optS("errorMessage"), Following: optS("following"),
		Speed: n("speed"), QueuePosition: optN("queuePosition"), SessionHeld: pyx.Truthy(m["sessionHeld"]),
	}
	if r.Engine == "" {
		r.Engine = EngineAria2
	}
	for _, g := range pyx.L(m["followedBy"]) {
		r.FollowedBy = append(r.FollowedBy, pyx.Str(g))
	}
	if _, ok := m["verifiedLength"]; ok {
		r.Aria2 = &Aria2Info{VerifiedLength: n("verifiedLength"), VerifyPending: pyx.Truthy(m["verifyPending"])}
	}
	if _, ok := m["qbState"]; ok {
		r.QBit = &QBitInfo{DownloadOnly: pyx.Truthy(m["downloadOnly"]), Sequential: pyx.Truthy(m["sequential"]),
			FirstLastPiece: pyx.Truthy(m["firstLastPiece"]), State: str("qbState"),
			AddedOn: optN("addedOn"), CompletedOn: optN("completedOn")}
	}
	if d, ok := m["device"].(map[string]any); ok {
		r.Device = &RemoteDevice{ID: pyx.StrOr(d["id"], ""), Name: pyx.StrOr(d["name"], ""), Link: pyx.StrOr(d["link"], "")}
	}
	if j, ok := m["remote"].(map[string]any); ok {
		r.Job = &RemoteJob{Stage: pyx.StrOr(j["stage"], ""), Folder: pyx.StrOr(j["folder"], ""), Path: pyx.StrOr(j["path"], ""),
			Kind: pyx.StrOr(j["kind"], ""), AddedBy: pyx.StrOr(j["addedBy"], ""), Mine: pyx.Truthy(j["mine"]),
			Copied: pyx.Truthy(j["copied"]), Copying: pyx.Truthy(j["copying"]), CanCopy: pyx.Truthy(j["canCopy"])}
	}
	if v, ok := m["measuredSpeed"]; ok {
		r.Measured = true
		if v != nil {
			r.MeasuredSpeed = Ptr(pyx.IntOr(v, 0))
		}
	}
	if v, ok := m["fileExists"]; ok {
		r.FileExists = Ptr(pyx.Truthy(v))
	}
	if v, ok := m["addedAt"]; ok && v != nil {
		r.AddedAt = Ptr(pyx.FloatOr(v, 0))
		if f, ok := m["finishedAt"]; ok && f != nil {
			r.FinishedAt = Ptr(pyx.FloatOr(f, 0))
		}
	}
	return r
}
