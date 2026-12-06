package out

import (
	"strings"
	"time"

	"github.com/alexjoedt/ark"
)

// Snapshot is the JSON shape of a snapshot, frozen for 1.x. The
// library struct is mapped here so its field names can move without
// breaking scripts. Its strings are in the form the repository stores
// ([ark.StoredString]): JSON holds no bytes that are not UTF-8.
type Snapshot struct {
	ID         ark.SnapshotID    `json:"id"`
	CreatedAt  time.Time         `json:"created_at"`
	SourceName string            `json:"source_name"`
	SourceType string            `json:"source_type"`
	Host       string            `json:"host"`
	Tags       []string          `json:"tags"`
	Comment    string            `json:"comment"`
	Excludes   []string          `json:"excludes"`
	Labels     map[string]string `json:"labels"`
	ParentID   ark.SnapshotID    `json:"parent_id"`
	Stats      ark.SnapshotStats `json:"stats"`
	Writer     string            `json:"writer"`
}

// NewSnapshot maps s. Tags, Excludes and Labels are never null.
func NewSnapshot(s *ark.Snapshot) Snapshot {
	return Snapshot{
		ID:         s.ID,
		CreatedAt:  s.CreatedAt,
		SourceName: ark.StoredString(s.SourceName),
		SourceType: ark.StoredString(string(s.SourceType)),
		Host:       ark.StoredString(s.Host),
		Tags:       stored(s.Tags),
		Comment:    ark.StoredString(s.Comment),
		Excludes:   stored(s.Excludes),
		Labels:     Labels(s.Labels),
		ParentID:   s.ParentID,
		Stats:      s.Stats,
		Writer:     s.Writer,
	}
}

// Backup is the JSON shape of a backup or import result: the snapshot and its
// warnings, one per entry in walk order. An entry is there because it changed
// while the backup ran, and was left out or stored as read, or because it is
// stored whole but without an xattr under the reserved prefix "ark/", or
// both; the text tells them apart. Warnings is never null.
type Backup struct {
	Snapshot
	Warnings []string `json:"warnings"`
}

// NewBackup maps the snapshot a backup or an import returned.
func NewBackup(s *ark.Snapshot) Backup {
	w := make([]string, 0, len(s.Warnings))
	for _, err := range s.Warnings {
		w = append(w, err.Error())
	}
	return Backup{Snapshot: NewSnapshot(s), Warnings: w}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// stored is the stored form of each string of list, never null.
func stored(list []string) []string {
	res := make([]string, 0, len(list))
	for _, s := range list {
		res = append(res, ark.StoredString(s))
	}
	return res
}

// Labels is l with each value in its stored form, and never null in JSON.
func Labels(l map[string]string) map[string]string {
	res := make(map[string]string, len(l))
	for k, v := range l {
		res[k] = ark.StoredString(v)
	}
	return res
}

// Snapshots maps a list. The result is never null.
func Snapshots(list []*ark.Snapshot) []Snapshot {
	res := make([]Snapshot, 0, len(list))
	for _, s := range list {
		res = append(res, NewSnapshot(s))
	}
	return res
}

// Kept is the JSON shape of a snapshot forget keeps: the snapshot and the
// rules that keep it.
type Kept struct {
	Snapshot
	Reasons []string `json:"reasons"`
}

// KeptSnapshots maps a keep list with the reasons per snapshot ID. Neither
// the result nor a Reasons list is null.
func KeptSnapshots(list []*ark.Snapshot, reasons map[ark.SnapshotID][]string) []Kept {
	res := make([]Kept, 0, len(list))
	for _, s := range list {
		res = append(res, Kept{Snapshot: NewSnapshot(s), Reasons: orEmpty(reasons[s.ID])})
	}
	return res
}

// Warnings is the count of a snapshot's warnings with its noun.
func Warnings(n int64) string {
	if n == 1 {
		return "1 warning"
	}
	return Count(n) + " warnings"
}

// BackupRows are the summary rows of a backup: the snapshot, its files, the
// source size, and the data new after deduplication with what it took stored.
func BackupRows(snap *ark.Snapshot) []Row {
	st := snap.Stats
	files := Count(st.FileCount)
	var notes []string
	if st.FilesUnchanged > 0 {
		notes = append(notes, Count(st.FilesUnchanged)+" unchanged")
	}
	if st.Skipped > 0 {
		notes = append(notes, Count(st.Skipped)+" skipped")
	}
	if st.Warnings > 0 {
		notes = append(notes, Warnings(st.Warnings))
	}
	if len(notes) > 0 {
		files += "  (" + strings.Join(notes, ", ") + ")"
	}
	return []Row{
		R("snapshot", "%s", ShortID(snap.ID)),
		R("files", "%s", files),
		R("size", "%s", Bytes(st.TotalSize)),
		R("new", "%s, stored as %s", Bytes(st.NewChunksRawSize), Bytes(st.StoredSize)),
	}
}
