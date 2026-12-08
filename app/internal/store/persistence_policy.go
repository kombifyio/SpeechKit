package store

// PersistencePolicy is the slice of store settings a desktop can change
// while the process is running: whether audio is kept, how long history is
// kept, and the audio size cap. Zero retention days means keep forever.
type PersistencePolicy struct {
	SaveAudio               bool
	AudioRetentionDays      int
	MeetingRetentionDays    int
	TranscriptRetentionDays int
	MaxAudioStorageMB       int
}

// PersistencePolicyStore is implemented by stores whose retention and
// save_audio settings can change after open. A settings save must reach the
// open store; copying the values once at startup leaves the old policy in
// force until the next launch.
type PersistencePolicyStore interface {
	SetPersistencePolicy(PersistencePolicy)
}

var (
	_ PersistencePolicyStore = (*SQLiteStore)(nil)
	_ PersistencePolicyStore = (*PostgresStore)(nil)
)

type storedPolicy struct {
	saveAudio               bool
	audioRetentionDays      int
	meetingRetentionDays    int
	transcriptRetentionDays int
	maxStorageMB            int
}

func (s *sqlStore) policySnapshot() storedPolicy {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	return storedPolicy{
		saveAudio:               s.saveAudio,
		audioRetentionDays:      s.audioRetentionDays,
		meetingRetentionDays:    s.meetingRetentionDays,
		transcriptRetentionDays: s.transcriptRetentionDays,
		maxStorageMB:            s.maxStorageMB,
	}
}

// SetPersistencePolicy replaces the live retention policy and runs one
// maintenance pass under it. A later save that turns retention on also
// starts the daily loop when construction had nothing to enforce.
func (s *sqlStore) SetPersistencePolicy(p PersistencePolicy) {
	s.policyMu.Lock()
	s.saveAudio = p.SaveAudio
	s.audioRetentionDays = p.AudioRetentionDays
	s.meetingRetentionDays = p.MeetingRetentionDays
	s.transcriptRetentionDays = p.TranscriptRetentionDays
	s.maxStorageMB = p.MaxAudioStorageMB
	s.policyMu.Unlock()
	s.runMaintenancePass()
	s.startPeriodicMaintenance()
}
