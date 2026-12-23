package lock_manager

import (
	"context"
	"sync"

	"github.com/samber/lo"

	"github.com/werf/lockgate"
	"github.com/werf/werf/v3/pkg/storage"
)

type clientRecordStorage struct {
	storage.StagesStorage
	mutex    sync.Mutex
	records  []*storage.ClientIDRecord
	readErr  error
	writeErr error
}

var _ storage.StagesStorage = (*clientRecordStorage)(nil)

func (s *clientRecordStorage) GetClientIDRecords(_ context.Context, _ string, _ ...storage.Option) ([]*storage.ClientIDRecord, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]*storage.ClientIDRecord(nil), s.records...), s.readErr
}

func (s *clientRecordStorage) PostClientIDRecord(_ context.Context, _ string, record *storage.ClientIDRecord) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	s.records = append(s.records, record)
	return nil
}

type syncServerRecordStorage struct {
	storage.StagesStorage
	records  []*storage.SyncServerRecord
	readErr  error
	writeErr error
}

var _ storage.StagesStorage = (*syncServerRecordStorage)(nil)

func (s *syncServerRecordStorage) GetSyncServerRecords(_ context.Context, _ string, _ ...storage.Option) ([]*storage.SyncServerRecord, error) {
	return s.records, s.readErr
}

func (s *syncServerRecordStorage) PostSyncServerRecord(_ context.Context, _ string, record *storage.SyncServerRecord) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	s.records = append(s.records, record)
	return nil
}

func (s *syncServerRecordStorage) servers() []string {
	return lo.Map(s.records, func(record *storage.SyncServerRecord, _ int) string { return record.Server })
}

type observedTestLocker struct {
	onAcquire func()
	err       error
}

var _ lockgate.Locker = (*observedTestLocker)(nil)

func (l *observedTestLocker) Acquire(name string, _ lockgate.AcquireOptions) (bool, lockgate.LockHandle, error) {
	l.onAcquire()
	return l.err == nil, lockgate.LockHandle{LockName: name}, l.err
}

func (l *observedTestLocker) Release(_ lockgate.LockHandle) error {
	return nil
}
