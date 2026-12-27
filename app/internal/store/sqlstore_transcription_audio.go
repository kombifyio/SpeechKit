package store

import (
	"context"
	"fmt"
)

// UpdateTranscriptionAudio completes an existing live entry using the same
// scoped asset persistence and retention policy as batch dictation.
func (s *sqlStore) UpdateTranscriptionAudio(ctx context.Context, id, durationMs int64, audioData []byte) error {
	// The file is written before the write transaction opens: no disk I/O while
	// holding the write lock an erasure may be waiting for.
	var existing int
	if err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		return q.QueryRowContext(ctx, s.dialect.rebind(`SELECT COUNT(*) FROM transcription_audio_assets WHERE transcription_id = ? AND role = 'source'`), id).Scan(&existing)
	}); err != nil {
		return err
	}
	var persisted string
	var err error
	if existing == 0 {
		persisted, err = s.persistAudio(audioAssetInputFromBytes(audioData), "")
		if err != nil {
			return err
		}
	}
	committed := false
	defer func() { s.discardUncommittedAudio(ctx, persisted, committed) }()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is harmless
	scopes, err := s.scopesIn(ctx, tx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	result, err := tx.ExecContext(ctx, s.dialect.rebind(`UPDATE transcriptions SET duration_ms = ? WHERE id = ? AND `+inScope), append([]any{durationMs, id}, scopeArgs...)...)
	if err != nil {
		return err
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return fmt.Errorf("transcription %d not found", id)
	}
	// Another writer may have attached source audio meanwhile: then this file
	// is not recorded and is discarded.
	if err := tx.QueryRowContext(ctx, s.dialect.rebind(`SELECT COUNT(*) FROM transcription_audio_assets WHERE transcription_id = ? AND role = 'source'`), id).Scan(&existing); err != nil {
		return err
	}
	audioPath := persisted
	if existing != 0 {
		audioPath = ""
	}
	if audioPath != "" {
		if err := recordScopedAudioAsset(ctx, tx, s.dialect.name, scopes.own, "transcription", id, audioPath, durationMs); err != nil {
			return err
		}
	}
	if err := s.refreshScopeStats(ctx, tx, scopes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = audioPath != ""
	s.scheduleMaintenance() //nolint:contextcheck // maintenance is independent of this request
	return nil
}
