package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeDatedSound(t *testing.T, directory, filename, audio string, at time.Time) {
	t.Helper()
	filename = filepath.Join(directory, filename)
	if err := os.WriteFile(filename, []byte(audio), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filename, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestCreationBackfillRecoversMigrationDatesAndPersistsThem(t *testing.T) {
	directory, legacy := t.TempDir(), t.TempDir()
	old := time.Date(2024, 8, 10, 20, 0, 0, 0, time.UTC)
	migrated := old.AddDate(1, 0, 0)
	exact := old.AddDate(2, 0, 0)
	for _, file := range []struct{ name, audio string }{
		{"Renamed.mp3", "unique audio"}, {"Same name.ogg", "duplicate"},
		{"Ambiguous.ogg", "duplicate"}, {"Changed.mp3", "new encoding"},
		{"Uploaded.mp3", "upload"}, {"Variants.mp3", "mp3"},
	} {
		writeDatedSound(t, directory, file.name, file.audio, migrated)
	}
	writeDatedSound(t, directory, "Variants.ogg", "ogg", old)
	writeDatedSound(t, legacy, "Original.mp3", "unique audio", old)
	writeDatedSound(t, legacy, "Same name.ogg", "duplicate", old)
	writeDatedSound(t, legacy, "Other.ogg", "duplicate", old.Add(-time.Hour))
	writeDatedSound(t, legacy, "Changed.mp3", "old encoding", old)
	writeDatedSound(t, legacy, "Uploaded.mp3", "upload", old)
	db := testDatabase(t, filepath.Join(t.TempDir(), "sounds.sqlite3"))
	if _, err := db.Exec("INSERT INTO sound_uploads VALUES(?,?,?,?)", "Uploaded.mp3", "user", "uploader", exact.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	store, err := newSoundMetadataStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.backfillCreationTimes(directory, legacy); err != nil {
		t.Fatal(err)
	}
	for name, expected := range map[string]time.Time{
		"Renamed": old, "Same name": old, "Ambiguous": migrated,
		"Changed": migrated, "Uploaded": exact, "Variants": old,
	} {
		entry := store.Snapshot()[name]
		if entry.CreatedAt != expected.Format(time.RFC3339Nano) || entry.CreatedAtEstimated != (name != "Uploaded") {
			t.Errorf("%s: %+v; expected %v", name, entry, expected)
		}
	}
	before := store.Snapshot()["Renamed"]
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := newSoundMetadataStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	writeDatedSound(t, directory, "Renamed.mp3", "unique audio", time.Now())
	writeDatedSound(t, legacy, "Original.mp3", "unique audio", old.Add(-time.Hour))
	if err := reopened.backfillCreationTimes(directory, legacy); err != nil {
		t.Fatal(err)
	}
	if got := reopened.Snapshot()["Renamed"]; got != before {
		t.Fatalf("persisted estimate changed after restart/copy: %+v", got)
	}
}

func TestNewCreationTimeSurvivesEditsAndRenaming(t *testing.T) {
	db := testDatabase(t, filepath.Join(t.TempDir(), "sounds.sqlite3"))
	store, err := newSoundMetadataStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Now().UTC().Add(-time.Hour)
	if err := store.recordCreationTime("Saved", at); err != nil {
		t.Fatal(err)
	}
	if err := store.recordCreationTime("Saved", time.Now()); err != nil {
		t.Fatal(err)
	}
	store.editDetails("Saved", "Description", false, "", "")
	if err := store.changeLibraryName("Saved", "Renamed", []string{"Saved.ogg"}, 0); err != nil {
		t.Fatal(err)
	}
	if got := store.Snapshot()["Renamed"]; got.CreatedAt != at.Format(time.RFC3339Nano) || got.CreatedAtEstimated || got.Description != "Description" {
		t.Fatalf("creation time lost on edit/rename: %+v", got)
	}
	var recorded string
	if err := db.QueryRow("SELECT created_at FROM sound_creation WHERE name='Renamed'").Scan(&recorded); err != nil || recorded != at.Format(time.RFC3339Nano) {
		t.Fatalf("renamed record: %s %v", recorded, err)
	}
	if err := store.changeLibraryName("Renamed", "", []string{"Renamed.ogg"}, 0); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM sound_creation").Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleted creation record remains: %d %v", count, err)
	}
	if err := store.saveUploadedDetails("Upload", "", "", "", uploadIdentity{ID: "user", Username: "uploader"}); err != nil {
		t.Fatal(err)
	}
	entry := store.Snapshot()["Upload"]
	if err := db.QueryRow("SELECT uploaded_at FROM sound_uploads WHERE filename='Upload.mp3'").Scan(&recorded); err != nil || entry.CreatedAt != recorded || entry.CreatedAtEstimated {
		t.Fatalf("upload creation time: %+v %s %v", entry, recorded, err)
	}
}

func TestUploadCreationFailureRollsBackDetails(t *testing.T) {
	db := testDatabase(t, filepath.Join(t.TempDir(), "sounds.sqlite3"))
	store, err := newSoundMetadataStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := db.Exec("DROP TABLE sound_creation"); err != nil {
		t.Fatal(err)
	}
	if err := store.saveUploadedDetails("Upload", "description", "", "", uploadIdentity{ID: "user", Username: "uploader"}); err == nil {
		t.Fatal("upload succeeded without recording creation time")
	}
	for _, table := range []string{"sound_metadata", "sound_uploads", "sound_emoji_overrides"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("failed upload left %s rows: %d %v", table, count, err)
		}
	}
	if len(store.Snapshot()) != 0 {
		t.Fatal("failed upload published metadata")
	}
}
