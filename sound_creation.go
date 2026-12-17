package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type soundCreationTime struct {
	at        time.Time
	estimated bool
}

func (m *SoundMetadataStore) loadCreationTimes() error {
	rows, err := m.db.Query("SELECT name,created_at,estimated FROM sound_creation")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, at string
		var estimated bool
		if err := rows.Scan(&name, &at, &estimated); err != nil {
			return err
		}
		entry := m.data.Sounds[name]
		entry.CreatedAt, entry.CreatedAtEstimated = at, estimated
		m.data.Sounds[name] = entry
	}
	return rows.Err()
}

// Persist once: copying audio, editing details, and uploading to a Discord slot
// must not change when the sound first entered the library.
func (m *SoundMetadataStore) recordCreationTime(name string, at time.Time) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.data.Sounds[name]
	if entry.CreatedAt != "" {
		return nil
	}
	entry.CreatedAt = at.UTC().Format(time.RFC3339Nano)
	if _, err := m.db.Exec("INSERT INTO sound_creation(name,created_at,estimated) VALUES(?,?,0)", name, entry.CreatedAt); err != nil {
		return err
	}
	m.data.Sounds[name] = entry
	m.version++
	return nil
}

// Recover old dates only for sounds without a persisted creation time. The
// legacy copy retained pre-migration mtimes; accept those only when audio bytes
// match, preferring the same filename and otherwise requiring a unique match.
func (m *SoundMetadataStore) backfillCreationTimes(directory, legacyDirectory string) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	files, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	candidates := make(map[string]soundCreationTime)
	paths := make(map[string][]string)
	now := time.Now().Add(5 * time.Minute)
	validTime := func(at time.Time) bool { return at.Unix() > 0 && !at.After(now) }
	for _, file := range files {
		ext := filepath.Ext(file.Name())
		if file.IsDir() || (ext != ".mp3" && ext != ".ogg") {
			continue
		}
		name := strings.TrimSuffix(file.Name(), ext)
		if m.data.Sounds[name].CreatedAt != "" {
			continue
		}
		info, err := file.Info()
		if err != nil {
			return err
		}
		paths[name] = append(paths[name], filepath.Join(directory, file.Name()))
		if at := info.ModTime(); validTime(at) {
			if old, ok := candidates[name]; !ok || at.Before(old.at) {
				candidates[name] = soundCreationTime{at: at, estimated: true}
			}
		}
	}
	if len(paths) == 0 {
		return nil
	}
	rows, err := m.db.Query("SELECT filename,uploaded_at FROM sound_uploads")
	if err != nil {
		return err
	}
	for rows.Next() {
		var filename, uploaded string
		if err := rows.Scan(&filename, &uploaded); err != nil {
			rows.Close()
			return err
		}
		name := strings.TrimSuffix(filename, filepath.Ext(filename))
		if _, ok := paths[name]; !ok {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, uploaded)
		if err != nil || !validTime(at) {
			continue
		}
		if old, ok := candidates[name]; !ok || old.estimated || at.Before(old.at) {
			candidates[name] = soundCreationTime{at: at}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// An absent legacy directory is normal on other installations.
	legacyFiles, err := os.ReadDir(legacyDirectory)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	currentInfo, _ := os.Stat(directory)
	legacyInfo, _ := os.Stat(legacyDirectory)
	if legacyInfo != nil && currentInfo != nil && !os.SameFile(currentInfo, legacyInfo) {
		type legacySound struct {
			filename string
			at       time.Time
		}
		byHash := make(map[[32]byte][]legacySound)
		for _, file := range legacyFiles {
			ext := filepath.Ext(file.Name())
			if file.IsDir() || (ext != ".mp3" && ext != ".ogg") {
				continue
			}
			info, err := file.Info()
			if err != nil || !validTime(info.ModTime()) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(legacyDirectory, file.Name()))
			if err != nil {
				continue
			}
			hash := sha256.Sum256(data)
			byHash[hash] = append(byHash[hash], legacySound{file.Name(), info.ModTime()})
		}
		for name, filenames := range paths {
			if candidate, ok := candidates[name]; ok && !candidate.estimated {
				continue
			}
			for _, filename := range filenames {
				data, err := os.ReadFile(filename)
				if err != nil {
					return err
				}
				matches := byHash[sha256.Sum256(data)]
				for _, match := range matches {
					if len(matches) != 1 && match.filename != filepath.Base(filename) {
						continue
					}
					if old, ok := candidates[name]; !ok || match.at.Before(old.at) {
						candidates[name] = soundCreationTime{at: match.at, estimated: true}
					}
				}
			}
		}
	}
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for name, candidate := range candidates {
		if _, err := tx.Exec("INSERT INTO sound_creation(name,created_at,estimated) VALUES(?,?,?)", name, candidate.at.UTC().Format(time.RFC3339Nano), candidate.estimated); err != nil {
			return fmt.Errorf("creation time for %q: %w", name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for name, candidate := range candidates {
		entry := m.data.Sounds[name]
		entry.CreatedAt, entry.CreatedAtEstimated = candidate.at.UTC().Format(time.RFC3339Nano), candidate.estimated
		m.data.Sounds[name] = entry
	}
	m.version++
	return nil
}
