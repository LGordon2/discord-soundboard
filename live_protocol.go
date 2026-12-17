package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
)

type liveSlot struct {
	Volume    float64 `json:"volume"`
	Slot      int     `json:"slot"`
	ID        string  `json:"id,omitempty"`
	Name      string  `json:"name,omitempty"`
	CanSend   bool    `json:"canSend,omitempty"`
	CanSave   bool    `json:"canSave,omitempty"`
	CanRemove bool    `json:"canRemove,omitempty"`
	Username  string  `json:"username,omitempty"`
	Avatar    string  `json:"avatar,omitempty"`
	Guild     string  `json:"guild,omitempty"`
}
type liveFile struct {
	Name string `json:"name"`
	Ext  string `json:"ext"`
}
type liveEvent struct {
	Type     string                `json:"type"`
	Slots    []liveSlot            `json:"slots,omitempty"`
	Full     bool                  `json:"full,omitempty"`
	Hidden   []string              `json:"hidden,omitempty"`
	HasEmpty bool                  `json:"hasEmpty,omitempty"`
	Library  *[]liveFile           `json:"library,omitempty"`
	Switches *SharedSwitchSnapshot `json:"switches,omitempty"`
	SoundID  string                `json:"soundID,omitempty"`
	Count    int                   `json:"count,omitempty"`
}

// Newline-delimited events allow a board update and its loading-state completion
// to travel in one WebSocket message and be applied atomically by the client.
func liveFrame(event any) []byte {
	data, err := json.Marshal(event)
	if err != nil {
		panic(err)
	}
	return append(data, '\n')
}

// Keep already-open, cached clients working during a deployment. New clients
// request JSON explicitly; this adapter is used only by legacy connections.
func legacyLiveFrame(data []byte) []byte {
	var out bytes.Buffer
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var event liveEvent
		if json.Unmarshal(line, &event) != nil {
			continue
		}
		switch event.Type {
		case "board":
			if event.Full {
				out.WriteString(`<div id="playable-sounds" role="region" aria-label="Uploaded soundboard">`)
			}
			for _, s := range event.Slots {
				var button any
				if s.ID != "" {
					button = deleteButton(s.ID, s.Guild, s.Username, s.Avatar, !s.CanRemove)
				}
				markup := soundCardComponent(s.Slot, s.ID, s.Name, s.CanSend, s.CanSave, s.CanRemove, button)
				out.WriteString(strings.Replace(markup, "<div ", fmt.Sprintf(`<div data-volume="%g" `, s.Volume), 1))
			}
			if event.Full {
				out.WriteString(`</div>`)
			}
			hidden := event.Hidden
			if hidden == nil {
				hidden = []string{}
			}
			names, _ := json.Marshal(hidden)
			fmt.Fprintf(&out, `<div id="addsoundscript" data-hidden-sounds="%s" data-has-empty="%t"></div>`, html.EscapeString(string(names)), event.HasEmpty)
			if event.Library != nil {
				out.WriteString(`<div id="storedsounds" role="region" aria-label="Sound library">`)
				for _, file := range *event.Library {
					out.WriteString(addSoundCardComponent(file.Name, file.Ext, "", false))
				}
				out.WriteString(`</div>`)
			}
		case "switches":
			value, _ := json.Marshal(event.Switches)
			fmt.Fprintf(&out, `<div id="switchstate" data-value="%s"></div>`, html.EscapeString(string(value)))
		case "metadata":
			out.WriteString(`<div id="soundmetadata" data-refresh="true"></div>`)
		case "played":
			fmt.Fprintf(&out, `<div id="playsound" data-play-sound="%s"></div>`, html.EscapeString(event.SoundID))
		case "viewers":
			fmt.Fprintf(&out, `<span id="user-count">%d</span>`, event.Count)
		}
	}
	return out.Bytes()
}

// Encode the tuple format from the same snapshot as v1. The outer field
// overrides liveEvent.Library without re-parsing a serialized object list.
func compactSnapshot(event liveEvent) []byte {
	if event.Library == nil {
		return liveFrame(event)
	}
	files := *event.Library
	tuples := make([][2]string, len(files))
	for i, file := range files {
		tuples[i] = [2]string{file.Name, file.Ext}
	}
	return liveFrame(struct {
		liveEvent
		Library [][2]string `json:"library"`
	}{event, tuples})
}

type liveProtocol int

const (
	protocolLegacy liveProtocol = iota
	protocolJSON
	protocolCompact
	liveProtocolCount
)

func requestedLiveProtocol(format, version string) liveProtocol {
	switch {
	case format != "json":
		return protocolLegacy
	case version == "2":
		return protocolCompact
	default:
		return protocolJSON
	}
}

// outboundFrame is shared by every client a message is broadcast to. Each
// protocol conversion runs once, and the PreparedMessage caches the deflated
// bytes, so N viewers cost one encode/compress rather than N.
type outboundFrame struct {
	snapshot *liveEvent // immutable, encoded only for protocols with viewers
	data     []byte
	once     [liveProtocolCount]sync.Once
	prepared [liveProtocolCount]*websocket.PreparedMessage
	err      [liveProtocolCount]error
}

func newOutboundFrame(data []byte) *outboundFrame { return &outboundFrame{data: data} }

// Keep the switch or metadata update in the same message as the library.
func newSnapshotFrame(snapshot liveEvent, trailing []byte) *outboundFrame {
	return &outboundFrame{snapshot: &snapshot, data: trailing}
}

func (f *outboundFrame) payload(protocol liveProtocol) []byte {
	data := f.data
	if f.snapshot != nil {
		if protocol == protocolCompact {
			return append(compactSnapshot(*f.snapshot), data...)
		}
		data = append(liveFrame(*f.snapshot), data...)
	}
	if protocol == protocolLegacy {
		return legacyLiveFrame(data)
	}
	return data
}

func (f *outboundFrame) message(protocol liveProtocol) (*websocket.PreparedMessage, error) {
	f.once[protocol].Do(func() {
		payload := f.payload(protocol)
		f.prepared[protocol], f.err[protocol] = websocket.NewPreparedMessage(websocket.TextMessage, payload)
	})
	return f.prepared[protocol], f.err[protocol]
}
