package state

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zerone-agents/jev-model-router/internal/routing"
	"maps"
	"slices"
	"time"

	cal "github.com/zerone-agents/jev-model-router/internal/calibration"
)

const calibrationBytes = 64 << 20
const dirtyKey = "unclean"

var errCalibrationData = errors.New("invalid calibration data")

type calibrationState struct {
	Key    cal.Key
	Book   *cal.Book
	Digest [32]byte
}

func loadCalibration(ctx context.Context, db queryer, now time.Time) (map[cal.Key]*cal.Book, error) {
	var dirty int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM calibration_states WHERE id=?", dirtyKey).Scan(&dirty); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SELECT s.id,s.payload,q.payload FROM calibration_states s LEFT JOIN calibration_samples q ON q.id=s.id WHERE s.id<>?", dirtyKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := make(map[cal.Key]*cal.Book)
	total := 0
	for rows.Next() {
		var id string
		var state, raw []byte
		if err := rows.Scan(&id, &state, &raw); err != nil {
			return nil, err
		}
		total += len(state) + len(raw) + 256
		if len(state) <= sha256.Size {
			return nil, errCalibrationData
		}
		digest := sha256.Sum256(state[sha256.Size:])
		if !bytes.Equal(digest[:], state[:sha256.Size]) {
			return nil, errCalibrationData
		}
		state = state[sha256.Size:]
		var a calibrationState
		if total > calibrationBytes || json.Unmarshal(state, &a) != nil || a.Book == nil || a.Book.Leaves == nil || a.Digest != sha256.Sum256(raw) || calibrationID(a.Key) != id || json.Unmarshal(raw, &a.Book.Nodes) != nil || !a.Book.Valid() {
			return nil, errCalibrationData
		}
		if dirty != 0 {
			a.Book.Recover()
		}
		a.Book.Expire(now)
		data[a.Key] = a.Book
	}
	return data, rows.Err()
}
func calibrationID(k cal.Key) string {
	raw, _ := json.Marshal(k)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func persistBook(ctx context.Context, tx *sql.Tx, key cal.Key, b *cal.Book, now time.Time) error {
	id := calibrationID(key)
	if b == nil {
		_, err := tx.ExecContext(ctx, "DELETE FROM calibration_states WHERE id=?", id)
		return err
	}
	raw, err := json.Marshal(b.Nodes)
	if err != nil {
		return err
	}
	header := *b
	header.Nodes = nil
	state, err := json.Marshal(calibrationState{key, &header, sha256.Sum256(raw)})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(state)
	state = append(sum[:], state...)
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO calibration_states VALUES(?,?,?)", id, state, now.UnixNano()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO calibration_samples VALUES(?,?)", id, raw)
	return err
}

func enforceCalibrationLimit(ctx context.Context, tx *sql.Tx, data map[cal.Key]*cal.Book, limit int) error {
	// Use the database's encoded sizes. Account for both table keys, metadata,
	// and fixed marker overhead, including when no observations are available.
	const usage = "SELECT 256+coalesce(sum(length(s.payload)+length(q.payload)+256),0) FROM calibration_states s JOIN calibration_samples q ON q.id=s.id"
	for {
		var total int
		if err := tx.QueryRowContext(ctx, usage).Scan(&total); err != nil {
			return err
		}
		if total <= limit {
			return nil
		}
		type item struct {
			key     cal.Key
			id      string
			created time.Time
			charge  int
		}
		var order []item
		for k, b := range data {
			byID := map[string]*item{}
			for _, n := range b.Nodes {
				for id, q := range n.Queries {
					v := byID[id]
					if v == nil {
						v = &item{key: k, id: id, created: q.Created}
						byID[id] = v
					}
					if q.Created.Before(v.created) {
						v.created = q.Created
					}
					raw, err := json.Marshal(q)
					if err != nil {
						return err
					}
					v.charge += len(raw)
				}
			}
			for _, v := range byID {
				order = append(order, *v)
			}
			if len(byID) == 0 {
				order = append(order, item{key: k, charge: 256})
			}
		}
		if len(order) == 0 {
			return errors.New("calibration capacity exhausted")
		}
		slices.SortFunc(order, func(a, b item) int {
			if c := a.created.Compare(b.created); c != 0 {
				return c
			}
			if c := cmp.Compare(a.key.Binding, b.key.Binding); c != 0 {
				return c
			}
			return cmp.Compare(a.id, b.id)
		})
		discard := map[cal.Key]map[string]bool{}
		for _, v := range order {
			if discard[v.key] == nil {
				discard[v.key] = map[string]bool{}
			}
			discard[v.key][v.id] = true
			total -= v.charge
			if total <= limit {
				break
			}
		}
		for k, ids := range discard {
			b := data[k].Clone()
			b.Evict(ids)
			data[k] = b
			empty := true
			for _, n := range b.Nodes {
				if len(n.Order) > 0 {
					empty = false
					break
				}
			}
			if empty {
				delete(data, k)
				b = nil
			}
			if err := persistBook(ctx, tx, k, b, time.Now()); err != nil {
				return err
			}
		}
	}
}

func (s *Store) StartCalibration(enabled bool) *cal.Runtime {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, err := loadCalibration(ctx, s.db, s.now())
	if err != nil {
		data = map[cal.Key]*cal.Book{}
	}
	if _, e := s.db.ExecContext(ctx, "INSERT OR REPLACE INTO calibration_states VALUES(?,X'01',0)", dirtyKey); e != nil {
		err = e
		data = map[cal.Key]*cal.Book{}
		enabled = false
	}
	var epoch uint64
	if e := s.db.QueryRowContext(ctx, "SELECT calibration_epoch FROM config_meta WHERE id=1").Scan(&epoch); e != nil {
		enabled = false
		err = e
	}
	if errors.Is(err, errCalibrationData) {
		if _, e := s.db.ExecContext(ctx, "DELETE FROM calibration_states WHERE id<>?", dirtyKey); e != nil {
			enabled = false
		}
	}
	r := cal.Restore(enabled && err == nil, data, err == nil, epoch)
	s.dynamic = r
	s.stopCal = make(chan struct{})
	s.doneCal = make(chan struct{})
	go func() {
		defer close(s.doneCal)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		var pending []cal.Feedback
		for {
			final := false
			select {
			case <-s.stopCal:
				final = true
			case <-ticker.C:
			}
			if len(pending) == 0 {
				pending = r.Drain()
			}
			if len(pending) > 0 || r.FencePending() || final || s.calibrationExpired() {
				if err := s.flushCalibration(pending, final); err != nil {
					r.Failed()
				} else {
					pending = nil
				}
			}
			if final {
				return
			}
		}
	}()
	return r
}
func (s *Store) StopCalibration() {
	if s.stopCal != nil {
		close(s.stopCal)
		<-s.doneCal
		s.stopCal = nil
	}
}
func (s *Store) calibrationExpired() bool {
	now := s.now()
	for _, b := range s.dynamic.State().Data {
		if b.Expired(now) {
			return true
		}
	}
	return false
}

func (s *Store) flushCalibration(items []cal.Feedback, final bool) error {
	s.calMu.Lock()
	defer s.calMu.Unlock()
	now := s.now()
	r := s.dynamic
	if !r.Restored() {
		return storageError()
	}
	if final {
		items = append(items, r.Drain()...)
	}
	old := r.State()
	next := &cal.Snapshot{Epoch: old.Epoch, Data: maps.Clone(old.Data)}
	for k, b := range old.Data {
		if b.Expired(now) || r.FencePending() || final {
			next.Data[k] = b.Clone()
			next.Data[k].Expire(now)
		}
	}
	for _, item := range items {
		if item.Epoch != old.Epoch {
			continue
		}
		b := next.Data[item.Key]
		switch b {
		case nil:
			b = cal.NewBook(item.Limit, item.Manual)
			b.Generation = old.Epoch << 32
		case old.Data[item.Key]:
			b = b.Clone()
		}
		next.Data[item.Key] = b
		b.Add(now, item.Observation)
	}
	r.ApplyFences(next)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := s.calDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, b := range next.Data {
		if b == old.Data[k] {
			continue
		}
		if len(b.Ratios(cal.Scope{})) == 0 && len(b.Leaves) == 0 {
			delete(next.Data, k)
			b = nil
		}
		if err := persistBook(ctx, tx, k, b, now); err != nil {
			return err
		}
	}
	if err := enforceCalibrationLimit(ctx, tx, next.Data, calibrationBytes); err != nil {
		return err
	}
	if final {
		if _, err = tx.ExecContext(ctx, "DELETE FROM calibration_states WHERE id=?", dirtyKey); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.Publish(next, now)
	return nil
}

// prepareCalibration runs under calMu and the same Settings transaction as the
// configuration edit or reset receipt. Publish only after commit succeeds.
func (s *Store) prepareCalibration(ctx context.Context, tx *sql.Tx, cfg routing.Snapshot, reset *cal.Reset) (*cal.Snapshot, error) {
	if s.dynamic == nil {
		return nil, nil
	}
	old := s.dynamic.State()
	if !s.dynamic.Restored() {
		// The empty startup snapshot cannot prove which rows a reset cleared.
		// Require a successful restart before acknowledging a reset. Ordinary
		// configuration changes still reconcile against the durable bindings.
		if reset != nil {
			return nil, storageError()
		}
		data, err := loadCalibration(ctx, tx, s.now())
		var epoch uint64
		if err != nil || tx.QueryRowContext(ctx, "SELECT calibration_epoch FROM config_meta WHERE id=1").Scan(&epoch) != nil {
			return nil, storageError()
		}
		old = &cal.Snapshot{Epoch: epoch, Data: data}
	}
	next := &cal.Snapshot{Epoch: old.Epoch + 1, Data: maps.Clone(old.Data)}
	targets := map[string]routing.Target{}
	for _, m := range cfg.Models {
		for _, p := range cfg.Providers {
			if m.ProviderID == p.ID {
				targets[m.ID] = routing.Target{Model: m, Provider: p}
				break
			}
		}
	}
	if reset != nil {
		if _, ok := targets[reset.ModelID]; !ok {
			return nil, routing.Fail("not_found", "model unavailable")
		}
	}
	for key, book := range old.Data {
		t, found := targets[key.Model]
		if !found || routing.CalibrationKey(t, key.Method) != key {
			delete(next.Data, key)
		} else {
			manual := routing.ManualFactor(t, key.Method)
			if reset != nil && reset.ModelID == key.Model {
				cp := book.Clone()
				cp.Reset(reset.Scope)
				next.Data[key] = cp
			} else if book.Limit != t.Model.Capabilities.ContextLimit || book.Manual != manual {
				cp := book.Clone()
				cp.Revalidate(t.Model.Capabilities.ContextLimit, manual)
				next.Data[key] = cp
			}
		}
	}
	s.dynamic.ApplyFences(next)
	for k, book := range old.Data {
		if next.Data[k] != book {
			if err := persistBook(ctx, tx, k, next.Data[k], s.now()); err != nil {
				return nil, storageError()
			}
		}
	}
	if err := enforceCalibrationLimit(ctx, tx, next.Data, calibrationBytes); err != nil {
		return nil, storageError()
	}
	if _, err := tx.ExecContext(ctx, "UPDATE config_meta SET calibration_epoch=? WHERE id=1", next.Epoch); err != nil {
		return nil, storageError()
	}
	return next, nil
}
