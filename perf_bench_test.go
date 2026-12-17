package main

import (
	"compress/flate"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// Uses the real ./sounds directory when present so the numbers reflect the
// actual library size and on-disk layout.
func BenchmarkLibraryAddSound(b *testing.B) {
	if _, err := os.Stat("sounds"); err != nil {
		b.Skip("no ./sounds directory")
	}
	previous := soundsDir
	soundsDir = "sounds"
	defer func() { soundsDir = previous }()
	files, uploads, _ := fetchStoredSounds()
	if len(files) == 0 {
		b.Skip("empty library")
	}
	b.Logf("library: %d files", len(files))
	target := files[len(files)/2]
	data, err := os.ReadFile(path.Join(soundsDir, target))
	if err != nil {
		b.Fatal(err)
	}
	b.Run("full_reload", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := fetchStoredSounds(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("incremental", func(b *testing.B) {
		b.ReportAllocs()
		lib := &soundLibrary{files: files, uploads: uploads}
		name := strings.TrimSuffix(target, path.Ext(target))
		for i := 0; i < b.N; i++ {
			lib.withStoredSound(target, prepareSoundboardSound(name, "audio/ogg", data))
		}
	})
}

func benchmarkSnapshot(files int) []byte {
	library := make([]liveFile, files)
	for i := range library {
		library[i] = liveFile{Name: fmt.Sprintf("Some Sound Name %d", i), Ext: ".ogg"}
	}
	event := liveEvent{Type: "board", Full: true, Library: &library, HasEmpty: true}
	for slot := 0; slot < soundboardSoundCount; slot++ {
		event.Slots = append(event.Slots, liveSlot{Slot: slot, ID: fmt.Sprint(1e17 + slot), Name: fmt.Sprintf("Board %d", slot), Volume: 1, CanSend: true, Username: "someone", Avatar: "https://cdn.discordapp.com/avatars/1/2.webp", Guild: guildID})
	}
	return liveFrame(event)
}

// Sends one 600-file library snapshot to N compressed WebSocket clients, as a
// library change or a save/upload does. Clients discard raw bytes without
// inflating, so the measured CPU is the server's.
func BenchmarkBroadcastSnapshot(b *testing.B) {
	frame := benchmarkSnapshot(600)
	for _, clients := range []int{1, 10} {
		conns := make(chan *websocket.Conn, clients)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				b.Error(err)
				return
			}
			c.SetCompressionLevel(flate.BestSpeed)
			conns <- c
		}))
		servers := make([]*websocket.Conn, 0, clients)
		for i := 0; i < clients; i++ {
			dialer := websocket.Dialer{EnableCompression: true}
			client, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				b.Fatal(err)
			}
			go io.Copy(io.Discard, client.UnderlyingConn())
			defer client.Close()
			servers = append(servers, <-conns)
		}
		b.Run(fmt.Sprintf("per_client/clients=%d", clients), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				for _, c := range servers {
					if err := c.WriteMessage(websocket.TextMessage, compactLiveFrame(frame)); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("shared/clients=%d", clients), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				shared := newOutboundFrame(frame)
				for _, c := range servers {
					message, err := shared.message(protocolCompact)
					if err != nil {
						b.Fatal(err)
					}
					if err := c.WritePreparedMessage(message); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		for _, c := range servers {
			c.Close()
		}
		server.Close()
	}
}
