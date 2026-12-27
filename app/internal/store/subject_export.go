package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SubjectExportStore hands an account everything the store holds for it: the
// same rows DeleteSubject would remove, read instead of deleted.
type SubjectExportStore interface {
	// ExportSubject reads the rows of the subject, the newest first, until
	// maxBytes are used, and names the files these rows recorded.
	ExportSubject(ctx context.Context, subject string, maxBytes int) (SubjectExport, error)
}

var _ SubjectExportStore = (*SQLiteStore)(nil)
var _ SubjectExportStore = (*PostgresStore)(nil)

// SubjectExport is what an account holds.
type SubjectExport struct {
	Tables []SubjectExportTable
	Files  []SubjectExportFile
}

// SubjectExportTable is one table's rows of the account. Total counts all of
// them; Rows holds those that fit.
type SubjectExportTable struct {
	Name  string
	Total int64
	Rows  []json.RawMessage
}

// SubjectExportFile is a file a row recorded. Wakeword paths are relative to the
// wake-word audio directory, which only the caller knows; every other path is
// opened through ContainedFile.
type SubjectExportFile struct {
	Table    string
	RowID    string
	MimeType string
	Path     string
	Wakeword bool
}

const (
	subjectScopeIDs     = `(SELECT id FROM storage_scopes WHERE user_id = ?)`
	heldTranscriptions  = `(SELECT id FROM transcriptions WHERE owner_user_id = ? OR scope_id IN ` + subjectScopeIDs + `)`
	heldQuickNotes      = `(SELECT id FROM quick_notes WHERE scope_id IN ` + subjectScopeIDs + `)`
	heldVoiceSessions   = `(SELECT id FROM voice_agent_sessions WHERE owner_user_id = ? OR scope_id IN ` + subjectScopeIDs + `)`
	heldRecordings      = `(SELECT id FROM recording_sessions WHERE owner_user_id = ? OR scope_id IN ` + subjectScopeIDs + `)`
	heldInSubjectScopes = `scope_id IN ` + subjectScopeIDs
	heldAsOwnerOrScope  = `owner_user_id = ? OR ` + heldInSubjectScopes
)

// heldTable is one table with the rows of an account, whether the row names the
// account itself or lies in one of its storage scopes. It covers what
// subjectTables and deleteScopeInTx delete together.
type heldTable struct {
	name  string
	where string
	// order puts the newest rows first.
	order string
	// large tables share the room the small ones leave.
	large bool
}

var heldTables = []heldTable{
	{name: "storage_scopes", where: `user_id = ?`, order: `id DESC`},
	{name: "store_stats", where: heldInSubjectScopes, order: `scope_id DESC`},
	{name: "notebooks", where: heldInSubjectScopes, order: `id DESC`},
	{name: "user_dictionary_entries", where: heldInSubjectScopes, order: `id DESC`},
	{name: "customization_lexicons", where: heldInSubjectScopes, order: `created_at DESC, id`},
	{name: "customization_rulesets", where: heldInSubjectScopes, order: `created_at DESC, id`},
	{name: "customization_words", where: heldInSubjectScopes, order: `created_at DESC, id`},
	{name: "customization_replacements", where: heldInSubjectScopes, order: `created_at DESC, id`},
	{name: "recording_sessions", where: heldAsOwnerOrScope, order: `id DESC`},
	{name: "recording_session_notes", where: `session_id IN ` + heldRecordings, order: `id DESC`},
	{name: "quick_notes", where: heldInSubjectScopes, order: `id DESC`},
	{name: "voice_turn_receipts", where: `owner_user_id = ?`, order: `created_at DESC`, large: true},
	{name: "wakeword_activations", where: `owner_user_id = ?`, order: `captured_at DESC, id`, large: true},
	{name: "recording_session_exports", where: `session_id IN ` + heldRecordings, order: `id DESC`, large: true},
	{name: "recording_session_snapshots", where: `session_id IN ` + heldRecordings, order: `id DESC`, large: true},
	{name: "transcription_audio_assets", where: `transcription_id IN ` + heldTranscriptions, order: `transcription_id DESC, audio_asset_id DESC`, large: true},
	{name: "quick_note_audio_assets", where: `quick_note_id IN ` + heldQuickNotes, order: `quick_note_id DESC, audio_asset_id DESC`, large: true},
	{name: "audio_assets", where: `(owner_kind = 'transcription' AND owner_id IN ` + heldTranscriptions + `) OR ` + heldInSubjectScopes, order: `id DESC`, large: true},
	{name: "recording_session_enhancements", where: `session_id IN ` + heldRecordings, order: `id DESC`, large: true},
	{name: "meeting_summary_batches", where: `session_id IN ` + heldRecordings, order: `id DESC`, large: true},
	{name: "recording_session_imports", where: `session_id IN ` + heldRecordings, order: `id DESC`, large: true},
	{name: "voice_agent_session_summary_items", where: `session_id IN ` + heldVoiceSessions, order: `id DESC`, large: true},
	{name: "voice_agent_sessions", where: heldAsOwnerOrScope, order: `id DESC`, large: true},
	{name: "voice_agent_session_turns", where: `session_id IN ` + heldVoiceSessions, order: `id DESC`, large: true},
	{name: "transcriptions", where: heldAsOwnerOrScope, order: `id DESC`, large: true},
	{name: "recording_session_segments", where: `session_id IN ` + heldRecordings, order: `id DESC`, large: true},
}

// heldTables of this backend: on Postgres the voice-turn receipts belong to
// their own participant under row-level security.
func (s *sqlStore) heldTables() []heldTable {
	if s.dialect != dialectPostgres {
		return heldTables
	}
	out := make([]heldTable, 0, len(heldTables))
	for _, t := range heldTables {
		if t.name != "voice_turn_receipts" {
			out = append(out, t)
		}
	}
	return out
}

// subjectFileColumns are the columns that name a file, with the column of its
// type. The path itself is this server's own; the export names the file by the
// row that recorded it.
var subjectFileColumns = map[string]struct{ path, mimeType string }{
	"transcriptions":              {"audio_path", ""},
	"quick_notes":                 {"audio_path", ""},
	"audio_assets":                {"path", "mime_type"},
	"recording_session_snapshots": {"path", "mime_type"},
	"wakeword_activations":        {"audio_path", ""},
}

// Keep a row, its file references and all related counts in one snapshot.
// SQLite takes the snapshot at the first read.
func (s *sqlStore) beginSubjectSnapshot(ctx context.Context) (*sql.Tx, error) {
	var opts *sql.TxOptions
	if s.dialect == dialectPostgres {
		opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	return s.beginTx(ctx, opts)
}

func (s *sqlStore) ExportSubject(ctx context.Context, subject string, maxBytes int) (SubjectExport, error) {
	var out SubjectExport
	if strings.TrimSpace(subject) == "" {
		return out, errors.New("store: export needs a subject")
	}
	if err := s.unhandledVoiceTurnSubjects(ctx); err != nil {
		return out, err
	}
	tx, err := s.beginSubjectSnapshot(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback() //nolint:errcheck // a read has nothing to keep

	tables := s.heldTables()
	large := 0
	for _, t := range tables {
		if t.large {
			large++
		}
	}
	files := map[string]bool{}
	left := maxBytes
	for _, t := range tables {
		room := left
		if t.large {
			room = left / large
			large--
		}
		table, used, err := s.exportHeldTable(ctx, tx, t, subject, room, func(f SubjectExportFile) {
			if !files[f.Path] {
				files[f.Path] = true
				out.Files = append(out.Files, f)
			}
		})
		if err != nil {
			return SubjectExport{}, fmt.Errorf("export %s: %w", t.name, err)
		}
		confirmSubjectRightsEffect(ctx, SubjectRightsRead)
		left -= used
		if table.Total > 0 {
			out.Tables = append(out.Tables, table)
		}
	}
	return out, nil
}

func (s *sqlStore) countHeld(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, t heldTable, subject string) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, s.dialect.rebind(`SELECT COUNT(*) FROM `+t.name+` WHERE `+t.where), // #nosec G202 -- the table list above, no input.
		repeatArg(subject, countPlaceholders(t.where))...).Scan(&n)
	return n, err
}

// exportHeldTable reads one table. Every row is visited, so each file is named
// even when the rows no longer fit.
func (s *sqlStore) exportHeldTable(ctx context.Context, tx *sql.Tx, t heldTable, subject string, room int, file func(SubjectExportFile)) (SubjectExportTable, int, error) {
	table := SubjectExportTable{Name: t.name}
	total, err := s.countHeld(ctx, tx, t, subject)
	if err != nil || total == 0 {
		return table, 0, err
	}
	table.Total = total
	rows, err := tx.QueryContext(ctx, s.dialect.rebind(`SELECT * FROM `+t.name+` WHERE `+t.where+` ORDER BY `+t.order), // #nosec G202 -- the table list above, no input.
		repeatArg(subject, countPlaceholders(t.where))...)
	if err != nil {
		return table, 0, err
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	columns, err := rows.Columns()
	if err != nil {
		return table, 0, err
	}
	named, hasFiles := subjectFileColumns[t.name]
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	used, full := 0, false
	for rows.Next() {
		if full && !hasFiles {
			break
		}
		if err := rows.Scan(targets...); err != nil {
			return table, 0, err
		}
		if hasFiles {
			found := SubjectExportFile{Table: t.name, Wakeword: t.name == "wakeword_activations"}
			for i, column := range columns {
				switch column {
				case "id":
					found.RowID = exportText(values[i])
				case named.path:
					found.Path = exportText(values[i])
				case named.mimeType:
					found.MimeType = exportText(values[i])
				}
			}
			if strings.TrimSpace(found.Path) != "" {
				file(found)
			}
		}
		if full {
			continue
		}
		encoded, err := exportRow(columns, values, named.path)
		if err != nil {
			return table, 0, err
		}
		if used+len(encoded)+1 > room {
			full = true
			continue
		}
		used += len(encoded) + 1
		table.Rows = append(table.Rows, encoded)
	}
	return table, used, rows.Err()
}

// exportRow writes one row as a JSON object with its columns in table order,
// without the column that holds a path on this server.
func exportRow(columns []string, values []any, pathColumn string) (json.RawMessage, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	for i, column := range columns {
		if column == pathColumn {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		if err := exportValue(&out, column); err != nil {
			return nil, err
		}
		out.WriteByte(':')
		value := values[i]
		if strings.HasSuffix(column, "_json") {
			if text := strings.TrimSpace(exportText(value)); text != "" && json.Valid([]byte(text)) {
				if err := json.Compact(&out, []byte(text)); err != nil {
					return nil, err
				}
				continue
			}
		}
		if err := exportValue(&out, value); err != nil {
			return nil, err
		}
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func exportValue(out *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case time.Time:
		value = typed.UTC().Format(time.RFC3339Nano)
	case []byte:
		value = exportText(typed)
	}
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1) // the encoder's line end
	return nil
}

func exportText(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []byte:
		if utf8.Valid(typed) {
			return string(typed)
		}
		return base64.StdEncoding.EncodeToString(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		return fmt.Sprint(typed)
	}
}
