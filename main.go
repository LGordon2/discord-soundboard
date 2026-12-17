package main

import (
	"bytes"
	"compress/flate"
	"fmt"
	htmlEscape "html"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/segmentio/encoding/json"
	"github.com/tdewolff/minify"
	"github.com/tdewolff/minify/html"
)

type UserData struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Avatar   string `json:"avatar"`
}

type SoundData struct {
	SoundID   string   `json:"sound_id"`
	Volume    *float64 `json:"volume"`
	Name      string   `json:"name"`
	UserID    string   `json:"user_id"`
	User      UserData
	EmojiID   *string `json:"emoji_id"`
	EmojiName *string `json:"emoji_name"`
}

type VoiceState struct {
	ChannelID string `json:"channel_id"`
}

type GuildData struct {
	ID          string       `json:"id"`
	VoiceStates []VoiceState `json:"voice_states"`
}

type DiscordMessageData struct {
	Guilds           []GuildData `json:"guilds"`
	UserID           string      `json:"user_id"`
	ChannelID        string      `json:"channel_id"`
	Users            []UserData  `json:"users"`
	GuildID          string      `json:"guild_id"`
	SoundboardSounds []SoundData `json:"soundboard_sounds"`
}

type DiscordMessage struct {
	Type    *string     `json:"t"`
	GuildID *string     `json:"guild_id"`
	Data    interface{} `json:"d"`
}

type SoundboardSound struct {
	Volume float64
	Name   string
	ID     string
	UserID string
	Avatar string
}

var (
	clientID     string // OAuth application credentials for uploader identity.
	clientSecret string
	authToken    string // grab from a discord API call
	soundsDir    string // where you store sounds on the server (e.g. /home/user/sounds/...)
)

const guildID = "284709094588284929"   // Viznet
const channelID = "284709094588284930" // general channel
// const guildID = "752332599631806505"   // Faceclub
// const channelID = "752332599631806509" // general channel

const soundboardSoundCount = 8

var upgrader = websocket.Upgrader{
	ReadBufferSize:    32 * 1024,
	WriteBufferSize:   32 * 1024,
	EnableCompression: true,
} // use default options

func deleteButton(soundId, guildId, username, avatarCDN string, disabled bool) string {
	disabledProp := ""
	hiddenTooltip := ""
	if disabled {
		disabledProp = "disabled"
		hiddenTooltip = uploadedByComponent(username, avatarCDN)
	}

	return fmt.Sprintf(`<button data-action="delete" data-icon="minus" class="sound-control sound-delete" data-soundid="%s" data-guildid="%s" %s></button>%s`, soundId, guildId, disabledProp, hiddenTooltip)
}

func fetchStoredSounds() ([]string, storedSoundMap, error) {
	files, err := os.ReadDir(soundsDir)
	if err != nil {
		panic(err)
	}
	sort.Slice(files, func(i, j int) bool { return strings.ToLower(files[i].Name()) < strings.ToLower(files[j].Name()) })

	storedSounds := []string{}
	cachedSounds := make(storedSoundMap)
	for _, f := range files {
		ext := path.Ext(f.Name())
		if ext != ".ogg" && ext != ".mp3" {
			continue
		}
		nameWithoutExt := strings.TrimSuffix(f.Name(), ext)
		storedSounds = append(storedSounds, f.Name())
		data, err := os.ReadFile(path.Join(soundsDir, f.Name()))
		if err == nil && len(data) > 0 {
			mimeType := "audio/ogg"
			if ext == ".mp3" {
				mimeType = "audio/mpeg"
			}
			cachedSounds[f.Name()] = prepareSoundboardSound(nameWithoutExt, mimeType, data)
		} else {
			fmt.Printf("[warn] couldn't prefetch file %s\n", f.Name())
		}
	}
	return storedSounds, cachedSounds, nil
}

type SoundboardSoundWithOrdinal struct {
	SoundboardSound
	ordinal int
}

type UserInfo struct {
	UserID   string
	Username string
	Avatar   string
}

func main() {
	userInfoCache := make(map[string]UserInfo)
	var userInfoMu sync.RWMutex

	m := minify.New()
	m.AddFunc("text/html", html.Minify)

	var userIsInChannel atomic.Bool
	userIsInChannel.Store(false)
	var mu, soundsMu sync.RWMutex
	sounds := [soundboardSoundCount]SoundboardSound{}
	storedSounds, storedSoundMap, err := fetchStoredSounds()
	if err != nil {
		panic(err)
	}
	var library atomic.Pointer[soundLibrary]
	library.Store(&soundLibrary{files: storedSounds, uploads: storedSoundMap})
	var libraryMu sync.Mutex
	discordClient := NewDiscordRestClient(authToken, "")

	metadataFile := os.Getenv("SOUND_METADATA_FILE")
	if metadataFile == "" {
		metadataFile = filepath.Join("data", "sound-metadata.json")
	}
	analyticsFile := os.Getenv("ANALYTICS_FILE")
	if analyticsFile == "" {
		analyticsFile = filepath.Join("data", "analytics.json")
	}
	databaseFile := os.Getenv("DATABASE_FILE")
	if databaseFile == "" {
		databaseFile = filepath.Join("data", "soundboard.sqlite3")
	}
	database, err := openSoundboardDatabase(databaseFile, analyticsFile, metadataFile)
	if err != nil {
		log.Fatalf("opening local database: %v", err)
	}
	metadata, metadataErr := newSoundMetadataStore(database)
	if metadataErr != nil {
		log.Fatalf("loading sound metadata: %v", metadataErr)
	}
	if err := metadata.backfillCreationTimes(soundsDir, "sounds"); err != nil {
		log.Fatalf("saving sound creation times: %v", err)
	}
	discordClient.metadata = metadata
	analytics, err := newLocalAnalytics(database)
	if err != nil {
		log.Fatalf("loading local analytics: %v", err)
	}

	soundName := func(id string) (string, bool) {
		if id == "" {
			return "", false
		}
		soundsMu.RLock()
		defer soundsMu.RUnlock()
		for _, sound := range sounds {
			if sound.ID == id {
				return sound.Name, true
			}
		}
		return "", false
	}
	if analytics != nil {
		discordClient.onSoundCreated = func(name string) { analytics.Record("added", name) }
		discordClient.onSoundSent = func(id string) {
			name, ok := soundName(id)
			if !ok {
				name = "sound:" + id
			}
			analytics.Record("sent", name)
		}
	}
	if analytics != nil || metadata != nil {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-signals
			if analytics != nil {
				if err := analytics.Close(); err != nil {
					log.Printf("[warn] flushing analytics on shutdown: %v", err)
				}
			}
			if metadata != nil {
				if err := metadata.Close(); err != nil {
					log.Printf("[warn] flushing metadata on shutdown: %v", err)
				}
			}
			if err := database.Close(); err != nil {
				log.Printf("[warn] closing database: %v", err)
			}
			os.Exit(0)
		}()
	}
	analyticsRoutes := analyticsHandler(analytics, soundName, func(filename string) (string, bool) { return librarySoundName(soundsDir, filename) })
	http.Handle("/library-audio", libraryAudioHandler(soundsDir))

	http.Handle("/analytics/play", analyticsRoutes)

	msgUpdates := make(chan []byte, 100)
	sharedSwitches := newSharedSwitches(20*time.Second, func(frame []byte) { msgUpdates <- frame })
	publishMetadata := func() { msgUpdates <- liveFrame(liveEvent{Type: "metadata"}) }
	http.Handle("/sound-metadata", soundMetadataHandler(metadata, func(name string) bool {
		if name == "" {
			return false
		}
		soundsMu.RLock()
		for _, sound := range sounds {
			if sound.Name == name {
				soundsMu.RUnlock()
				return true
			}
		}
		soundsMu.RUnlock()
		if path.Base(name) != name {
			return false
		}
		for _, extension := range []string{".ogg", ".mp3"} {
			if info, err := os.Stat(path.Join(soundsDir, name+extension)); err == nil && !info.IsDir() {
				return true
			}
		}
		return false
	}, publishMetadata))

	soundUpdates := make(chan []SoundboardSoundWithOrdinal, 100)
	clients := make(map[*websocket.Conn]chan *outboundFrame)
	boardEvent := func(newSounds []SoundboardSoundWithOrdinal, wholeBoard bool) liveEvent {
		event := liveEvent{Type: "board", Full: wholeBoard}
		for _, sound := range newSounds {
			slot := liveSlot{Slot: sound.ordinal, ID: sound.ID, Name: sound.Name, Volume: sound.Volume, CanRemove: true}
			if sound.ID != "" {
				userInfoMu.RLock()
				user := userInfoCache[sound.UserID]
				userInfoMu.RUnlock()
				slot.CanSend = userIsInChannel.Load()
				slot.CanSave = !library.Load().uploads.containsName(sound.Name)
				slot.CanRemove = sound.UserID == discordClient.userID
				slot.Username = user.Username
				slot.Avatar = fmt.Sprintf("https://cdn.discordapp.com/avatars/%s/%s.webp", sound.UserID, user.Avatar)
				slot.Guild = guildID
			}
			event.Slots = append(event.Slots, slot)
		}
		soundsMu.RLock()
		for _, sound := range sounds {
			if sound == (SoundboardSound{}) {
				event.HasEmpty = true
			} else {
				event.Hidden = append(event.Hidden, sound.Name)
			}
		}
		soundsMu.RUnlock()
		return event
	}
	latestSoundUpdate := func(newSounds []SoundboardSoundWithOrdinal, wholeBoard bool) bytes.Buffer {
		var buf bytes.Buffer
		buf.Write(liveFrame(boardEvent(newSounds, wholeBoard)))
		return buf
	}
	updateStoredSounds := func(soundsWithOrdinal []SoundboardSoundWithOrdinal) *bytes.Buffer {
		event := boardEvent(soundsWithOrdinal, true)
		snapshot := library.Load()
		files := make([]liveFile, 0, len(snapshot.files))
		for _, file := range snapshot.files {
			ext := filepath.Ext(file)
			files = append(files, liveFile{Name: strings.TrimSuffix(file, ext), Ext: ext})
		}
		event.Library = &files
		var buf bytes.Buffer
		buf.Write(liveFrame(event))
		return &buf
	}

	allowlistFile := os.Getenv("UPLOAD_ALLOWLIST_FILE")
	if allowlistFile == "" {
		allowlistFile = filepath.Join(filepath.Dir(databaseFile), "upload-allowlist")
	}
	if file, err := os.OpenFile(allowlistFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
		file.Close()
	} else if !os.IsExist(err) {
		log.Printf("[warn] could not initialize upload allowlist: %v", err)
	}
	redirectURI := os.Getenv("DISCORD_REDIRECT_URI")
	if redirectURI == "" {
		redirectURI = "https://discord-soundboard.lewgordon.com/auth/discord/callback"
	}
	oauthID, oauthSecret := os.Getenv("DISCORD_CLIENT_ID"), os.Getenv("DISCORD_CLIENT_SECRET")
	if oauthID == "" {
		oauthID = clientID
	}
	if oauthSecret == "" {
		oauthSecret = clientSecret
	}
	uploadLogin := &uploadAuth{db: database, clientID: oauthID, clientSecret: oauthSecret, redirectURI: redirectURI, allowlistFile: allowlistFile, allowedIDs: os.Getenv("UPLOAD_ALLOWED_USER_IDS"), client: &http.Client{Timeout: 15 * time.Second}, tokenURL: "https://discord.com/api/oauth2/token", userURL: "https://discord.com/api/v10/users/@me", authorizeURL: "https://discord.com/oauth2/authorize", now: time.Now}
	uploadLogin.register(http.DefaultServeMux)
	requestRoutes := &requestsHandler{auth: uploadLogin, directory: soundsDir}
	http.Handle("/requests", requestRoutes)
	http.Handle("/analytics", &analyticsPageHandler{auth: uploadLogin, analytics: analytics})
	http.Handle("/analytics/data", analyticsDataHandler(uploadLogin, analyticsRoutes))
	adminRoutes := &adminHandler{auth: uploadLogin, directory: soundsDir, metadata: metadata, commitMu: &libraryMu, volumeChanged: publishMetadata, publish: func(oldName, newName string) {
		old := library.Load()
		files := make([]string, 0, len(old.files))
		uploads := make(map[string]CreateSoundboardSoundRequest, len(old.uploads))
		for _, filename := range old.files {
			ext := filepath.Ext(filename)
			if strings.TrimSuffix(filename, ext) == oldName {
				if newName == "" {
					continue
				}
				renamed := newName + ext
				files = append(files, renamed)
				if request, ok := old.uploads[filename]; ok {
					request.Name = newName
					uploads[renamed] = request
				}
			} else {
				files = append(files, filename)
				if request, ok := old.uploads[filename]; ok {
					uploads[filename] = request
				}
			}
		}
		sort.Slice(files, func(i, j int) bool { return strings.ToLower(files[i]) < strings.ToLower(files[j]) })
		library.Store(&soundLibrary{files: files, uploads: uploads})
		soundsMu.RLock()
		current := make([]SoundboardSoundWithOrdinal, 0, len(sounds))
		for slot, sound := range sounds {
			current = append(current, SoundboardSoundWithOrdinal{SoundboardSound: sound, ordinal: slot})
		}
		soundsMu.RUnlock()
		frame := updateStoredSounds(current)
		frame.Write(liveFrame(liveEvent{Type: "metadata"}))
		msgUpdates <- frame.Bytes()
	}}
	http.Handle("/admin", adminRoutes)
	requestRoutes.admin = adminRoutes

	http.Handle("/upload-sound", &soundUploadHandler{directory: soundsDir, authorize: uploadLogin.authorize, metadata: metadata, commitMu: &libraryMu, running: make(chan struct{}, 1), convert: convertUploadEdit, publish: func(filename string, request CreateSoundboardSoundRequest) {
		library.Store(library.Load().withStoredSound(filename, request))
		soundsMu.RLock()
		current := make([]SoundboardSoundWithOrdinal, 0, len(sounds))
		for slot, sound := range sounds {
			current = append(current, SoundboardSoundWithOrdinal{SoundboardSound: sound, ordinal: slot})
		}
		soundsMu.RUnlock()
		frame := updateStoredSounds(current)
		frame.Write(liveFrame(liveEvent{Type: "metadata"}))
		msgUpdates <- frame.Bytes()
	}})

	go func() {
		for newSounds := range soundUpdates {
			buf := latestSoundUpdate(newSounds, false)
			sharedSwitches.Resolve(newSounds)
			buf.Write(sharedSwitches.Frame())
			msgUpdates <- buf.Bytes()
		}
	}()
	go func() {
		for msgUpdate := range msgUpdates {
			frame := newOutboundFrame(msgUpdate)
			mu.RLock()
			for _, c := range clients {
				select {
				case c <- frame:
					// message sent successfully
				default:
					// channel full, drop message
					// Client will get next update anyway
				}
			}
			mu.RUnlock()
		}
	}()
	http.HandleFunc("/send-sound", func(w http.ResponseWriter, r *http.Request) {
		soundID := r.URL.Query().Get("soundID")
		if soundID == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		err := discordClient.SendSoundboardSound(guildID, channelID, soundID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[error] send soundboard err: %v\n", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		playSoundPayload := liveFrame(liveEvent{Type: "played", SoundID: soundID})
		mu.RLock()
		playFrame := newOutboundFrame(playSoundPayload)
		for _, clientChan := range clients {
			select {
			case clientChan <- playFrame:
			default:
				// client is slow, skip this update
			}
		}
		mu.RUnlock()
	})
	saveSoundFunc := func(soundID, soundName string) error {
		resp, err := http.DefaultClient.Get("https://cdn.discordapp.com/soundboard-sounds/" + soundID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[error] saving file: %v\n", err)
			return err
		}

		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("downloading sound: HTTP %d", resp.StatusCode)
		}

		contentType := resp.Header.Get("Content-Type")
		var extension string
		switch contentType {
		case "audio/mpeg", "audio/mp3", "audio/mpeg3":
			extension = "mp3"
		default:
			extension = "ogg"
		}

		data, err := io.ReadAll(resp.Body)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[error] saving file, could not read response body: %v\n", err)
			return err
		}
		if len(data) == 0 {
			return fmt.Errorf("downloading sound: empty body")
		}

		libraryMu.Lock()
		defer libraryMu.Unlock()
		if library.Load().uploads.containsName(soundName) {
			return nil
		}
		err = os.WriteFile(path.Join(soundsDir, soundName+"."+extension), data, 0644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[error] saving file, could not write to disk: %v\n", err)
			return err
		}
		if err := metadata.recordCreationTime(soundName, time.Now()); err != nil {
			os.Remove(path.Join(soundsDir, soundName+"."+extension))
			return fmt.Errorf("saving sound creation time: %w", err)
		}

		soundboardSound := SoundboardSoundWithOrdinal{}
		soundsWithOrdinal := make([]SoundboardSoundWithOrdinal, 0)
		soundsMu.RLock()
		for i, sound := range sounds {
			if sound.ID == soundID {
				soundboardSound = SoundboardSoundWithOrdinal{
					ordinal:         i,
					SoundboardSound: sound,
				}
			}
			soundsWithOrdinal = append(soundsWithOrdinal, SoundboardSoundWithOrdinal{
				ordinal:         i,
				SoundboardSound: sound,
			})
		}
		soundsMu.RUnlock()

		// Add only the saved file; re-reading the directory re-encoded every sound.
		mimeType := "audio/ogg"
		if extension == "mp3" {
			mimeType = "audio/mpeg"
		}
		library.Store(library.Load().withStoredSound(soundName+"."+extension, prepareSoundboardSound(soundName, mimeType, data)))
		if soundboardSound != (SoundboardSoundWithOrdinal{}) {
			soundUpdates <- []SoundboardSoundWithOrdinal{
				soundboardSound,
			}
		}
		msgUpdates <- updateStoredSounds(soundsWithOrdinal).Bytes()
		publishMetadata()

		return nil
	}

	http.HandleFunc("/save-sound", func(w http.ResponseWriter, r *http.Request) {
		soundID := r.URL.Query().Get("soundID")
		soundName := r.URL.Query().Get("soundName")
		if soundID == "" || soundName == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if err := saveSoundFunc(soundID, soundName); err != nil {
			fmt.Fprintf(os.Stderr, "[error] saving file: %v\n", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	})

	http.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Print("upgrade:", err)
			return
		}
		defer c.Close()
		c.SetCompressionLevel(flate.BestSpeed)
		protocol := requestedLiveProtocol(r.URL.Query().Get("format"), r.URL.Query().Get("v"))
		soundChan := make(chan *outboundFrame, 100)
		soundsWithOrdinal := make([]SoundboardSoundWithOrdinal, 0)
		soundsMu.RLock()
		for i, sound := range sounds {
			soundsWithOrdinal = append(soundsWithOrdinal, SoundboardSoundWithOrdinal{
				ordinal:         i,
				SoundboardSound: sound,
			})
		}
		soundsMu.RUnlock()

		waitChan := make(chan struct{})

		go func() {
			defer close(waitChan)
			defer c.Close()
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()

			for {
				var err error
				select {
				case <-ticker.C:
					err = c.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(2*time.Second))
				case sound, ok := <-soundChan:
					if !ok {
						return
					}
					c.SetWriteDeadline(time.Now().Add(10 * time.Second))
					var message *websocket.PreparedMessage
					if message, err = sound.message(protocol); err == nil {
						err = c.WritePreparedMessage(message)
					}
				}

				if err != nil {
					return
				}
			}
		}()
		// One complete snapshot preserves the reserved layout and avoids an
		// intermediate empty board or per-card replacement work on connection.
		initial := updateStoredSounds(soundsWithOrdinal)
		initialSwitches := sharedSwitches.Frame()
		initial.Write(initialSwitches)
		soundChan <- newOutboundFrame(initial.Bytes())

		mu.Lock()
		clients[c] = soundChan
		clientCount := len(clients)
		mu.Unlock()
		// Repair any switch-state change between the initial snapshot and registration.
		if current := sharedSwitches.Frame(); !bytes.Equal(current, initialSwitches) {
			soundChan <- newOutboundFrame(current)
		}

		msgUpdates <- liveFrame(liveEvent{Type: "viewers", Count: clientCount})

		for {
			_, _, err := c.ReadMessage()
			if err != nil {
				fmt.Printf("read error: %v\n", err)
				c.Close()
				break
			}
		}

		mu.Lock()
		delete(clients, c)
		clientCount = len(clients)
		mu.Unlock()

		close(soundChan)
		<-waitChan

		msgUpdates <- liveFrame(liveEvent{Type: "viewers", Count: clientCount})
	})
	staticFiles := staticHandler("./dist", func() [soundboardSoundCount]bool {
		soundsMu.RLock()
		current := sounds
		soundsMu.RUnlock()
		details := metadata.Snapshot()
		var described [soundboardSoundCount]bool
		for slot, sound := range current {
			described[slot] = strings.TrimSpace(details[sound.Name].Description) != ""
		}
		return described
	})
	http.Handle("/", staticFiles)

	trackedSwaps := &trackedSwapHandler{
		state: sharedSwitches,
		board: func() [soundboardSoundCount]SoundboardSound {
			soundsMu.RLock()
			defer soundsMu.RUnlock()
			return sounds
		},
		execute: func(input swapSoundInput) (CreateSoundboardSoundResponse, error) {
			return swapSoundResult(discordClient, library.Load().uploads, input)
		},
		refresh: func(current [soundboardSoundCount]SoundboardSound) {
			updates := make([]SoundboardSoundWithOrdinal, 0, len(current))
			for i, sound := range current {
				updates = append(updates, SoundboardSoundWithOrdinal{SoundboardSound: sound, ordinal: i})
			}
			soundUpdates <- updates
		},
	}
	http.Handle("/swap-sound", trackedSwaps)
	http.Handle("/delete-sound", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := deleteSound(discordClient, r.URL.Query().Get("guildID"), deleteSoundInput{
			SoundID: r.URL.Query().Get("soundID"),
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "%v", err)
			return
		}

		w.WriteHeader(http.StatusNoContent)
	}))
	http.HandleFunc("/add-sound", func(w http.ResponseWriter, r *http.Request) {
		location := r.URL.Query().Get("soundLocation")
		if location == "" {
			http.Error(w, "Missing sound location", 400)
			return
		}
		trackedSwaps.HandleInput(w, swapSoundInput{Add: addSoundInput{SoundLocation: location}})
	})
	http.Handle("/sounds", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		buf.WriteString("<ul>")
		soundsMu.RLock()
		for _, sound := range sounds {
			buf.WriteString(fmt.Sprintf("<li>%s (%s) <button onclick=\"new Audio('https://cdn.discordapp.com/soundboard-sounds/%s').play()\">Play</button><button data-action=\"delete\" data-soundid=\"%s\" data-guildid=\"%s\">Delete</button></li>", sound.Name, sound.ID, sound.ID, sound.ID, guildID))
		}
		soundsMu.RUnlock()
		for _, storedSound := range library.Load().files {
			buf.WriteString(fmt.Sprintf("<li class=\"add-sound-component\" data-soundname=\"%s\" data-soundext=\"%s\">%s <button data-action=\"add\">Add</button></li>", htmlEscape.EscapeString(strings.TrimSuffix(storedSound, path.Ext(storedSound))), path.Ext(storedSound), htmlEscape.EscapeString(storedSound)))
		}
		buf.WriteString("</ul>")
		w.Write(buf.Bytes())
	}))
	http.HandleFunc("/quickplay", func(w http.ResponseWriter, r *http.Request) {
		soundId := ""
		soundsMu.RLock()
		for _, sound := range sounds {
			if sound.Name == "NoOneHeard" {
				soundId = sound.ID
				break
			}
		}
		soundsMu.RUnlock()
		if soundId == "" {
			fmt.Fprintf(os.Stderr, "could not find NoOneHeard sound replacement\n")
			w.WriteHeader(500)
			return
		}

		err := discordClient.DeleteSoundboardSound(guildID, soundId) // there is no bathroom
		if err != nil {
			panic(err)
		}

		soundLocation := r.URL.Query().Get("soundLocation")
		data, err := os.ReadFile("/Users/lew/repos/discord-soundboard/sounds/" + soundLocation)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "[error] trouble reading file %s\n", soundLocation)
			return
		}

		arr := strings.Split(soundLocation, "/")
		nameAndExt := arr[len(arr)-1]

		extension := strings.TrimPrefix(filepath.Ext(nameAndExt), ".")
		name := strings.TrimSuffix(nameAndExt, extension)

		soundboardResponse, err := discordClient.CreateSoundboardSound(guildID, name, "audio/"+extension, data)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "[error] creating soundboard sound for %s %v\n", soundLocation, err)
			return
		}

		err = discordClient.SendSoundboardSound(guildID, channelID, soundboardResponse.SoundID)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "[error] send soundboard sound for %s %v\n", soundboardResponse.SoundID, err)
			return
		}

		err = discordClient.DeleteSoundboardSound(guildID, soundboardResponse.SoundID) // there is no bathroom
		if err != nil {
			panic(err)
		}

		data, err = os.ReadFile("/Users/lew/repos/discord-soundboard/sounds/NoOneHeard.ogg")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "[error] trouble reading file %s\n", soundLocation)
			return
		}

		_, err = discordClient.CreateSoundboardSound(guildID, "NoOneHeard", "audio/ogg", data)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, "[error] creating soundboard sound for %s %v\n", soundLocation, err)
			return
		}

		w.Write([]byte(fmt.Sprintf("<script type=\"text/javascript\">new Audio('http://localhost:3000/sounds/%s.%s').play();</script>", name, extension)))
	})
	go func() {
		port := "3000"
		fmt.Printf("starting http server on localhost:%s...\n", port)
		err := http.ListenAndServe("0.0.0.0:"+port, securityHeaders(http.DefaultServeMux, "./dist"))
		if err != nil {
			panic(err)
		}
	}()

	// Returns true on critical error
	connectDiscordWebsocket := func() (error, bool) {
		gatewayURL, compressed, err := discordGatewayURL(os.Getenv("DISCORD_GATEWAY_COMPRESSION"))
		if err != nil {
			return err, true
		}
		conn, _, err := websocket.DefaultDialer.Dial(gatewayURL, http.Header{})
		if err != nil {
			return err, true
		}
		done := make(chan struct{})
		defer func() {
			close(done)
			conn.Close()
		}()

		recvMsgChan := make(chan DiscordMessage, 100)

		go func() {
			reader := newDiscordGatewayReader(conn, compressed)
			defer reader.Close()
			defer close(recvMsgChan)
			defer func() {
				wire, decoded := reader.Stats()
				log.Printf("[discord-websocket] disconnected transport_compression=%t compressed_bytes=%d decoded_bytes=%d", compressed, wire, decoded)
			}()
			for {
				var msg DiscordMessage
				err := reader.ReadJSON(&msg)
				if err != nil {
					fmt.Fprintf(os.Stderr, "[discord-websocket] read error occurred shutting down: %v", err)
					return
				}

				switch msg.Data.(type) {
				case map[string]interface{}:
					data, err := json.Marshal(msg.Data)
					if err != nil {
						return
					}
					var dmd DiscordMessageData
					err = json.Unmarshal(data, &dmd)
					if err != nil {
						return
					}
					msg.Data = &dmd
				}

				if msg.Type != nil && *msg.Type == "READY" {
					wire, decoded := reader.Stats()
					log.Printf("[discord-websocket] READY transport_compression=%t compressed_bytes=%d decoded_bytes=%d", compressed, wire, decoded)
				}
				select {
				case recvMsgChan <- msg:
				case <-done:
					return
				}
			}
		}()

		// Transport compression is negotiated in the URL. Identify compress=false
		// intentionally leaves the separate per-payload compression mode disabled.
		err = conn.WriteMessage(websocket.TextMessage, []byte(`{"op":2,"d":{"token":"`+authToken+`","capabilities":30717,"properties":{"os":"Windows","browser":"Chrome","device":"","system_locale":"en-US","browser_user_agent":"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36","browser_version":"125.0.0.0","os_version":"10","referrer":"https://www.google.com/","referring_domain":"www.google.com","search_engine":"google","referrer_current":"","referring_domain_current":"","release_channel":"stable","client_build_number":301920,"client_event_source":null,"design_id":0},"presence":{"status":"unknown","since":0,"activities":[],"afk":false},"compress":false,"client_state":{"guild_versions":{}}}}`))
		if err != nil {
			return err, true
		}
		err = conn.WriteMessage(websocket.TextMessage, []byte(`{"op":31,"d":{"guild_ids":["`+guildID+`"]}}`))
		if err != nil {
			return err, false
		}

		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()

		msgChan := make(chan []byte, 100)

		go func() {
			for {
				select {
				case <-done:
					return
				case msg := <-msgChan:
					err := conn.WriteMessage(websocket.TextMessage, msg)
					if err != nil {
						fmt.Fprintf(os.Stderr, "[error] writing message to discord ws %v\n", err)
					}
					ticker.Reset(10 * time.Second)
				case <-ticker.C:
					err := conn.WriteMessage(websocket.TextMessage, []byte(`{"op":1,"d":4}`))
					if err != nil {
						return
					}
				}
			}
		}()

		fetchSoundboardSounds := func() {
			msgChan <- []byte(`{"op":31,"d":{"guild_ids":["` + guildID + `"]}}`)
		}

		for recvMsg := range recvMsgChan {
			if recvMsg.Type == nil || recvMsg.Data == nil {
				continue
			}

			dmd, ok := recvMsg.Data.(*DiscordMessageData)
			if !ok {
				continue
			}

			if *recvMsg.Type == "READY_SUPPLEMENTAL" {
				for _, guild := range dmd.Guilds {
					if guild.ID != guildID {
						continue
					}
					for _, voiceState := range guild.VoiceStates {
						if voiceState.ChannelID == channelID {
							userIsInChannel.Store(true)
						}
					}
				}
			} else if *recvMsg.Type == "READY" {
				for _, user := range dmd.Users {
					if user.Avatar != "" {
						userInfoMu.Lock()
						userInfoCache[user.ID] = UserInfo{
							UserID:   user.ID,
							Avatar:   user.Avatar,
							Username: user.Username,
						}
						userInfoMu.Unlock()
					}
				}
			} else if *recvMsg.Type == "SOUNDBOARD_SOUNDS" && dmd.GuildID == guildID {
				incoming := make([]SoundboardSound, 0, len(dmd.SoundboardSounds))
				metadataChanged := false
				for _, sound := range dmd.SoundboardSounds {
					if metadata != nil && metadata.SetEmoji(sound.Name, sound.EmojiID, sound.EmojiName) {
						metadataChanged = true
					}
					if sound.User.Avatar != "" {
						userInfoMu.Lock()
						old := userInfoCache[sound.UserID]
						old.Avatar = sound.User.Avatar
						userInfoCache[sound.UserID] = old
						userInfoMu.Unlock()
					}
					volume := 1.0
					if sound.Volume != nil {
						volume = *sound.Volume
					}
					incoming = append(incoming, SoundboardSound{Name: sound.Name, ID: sound.SoundID, UserID: sound.UserID, Avatar: sound.User.Avatar, Volume: volume})
				}
				soundsMu.Lock()
				newSounds, newUpdates := reconcileSounds(sounds, incoming)
				sounds = newSounds
				soundsMu.Unlock()
				// Publish readiness before optional CDN downloads and library rescans.
				if len(newUpdates) > 0 {
					soundUpdates <- newUpdates
				}
				if metadataChanged {
					publishMetadata()
				}
				for _, sound := range newSounds {
					if sound.ID != "" && !library.Load().uploads.containsName(sound.Name) {
						fmt.Printf("attempting to save new sound %v\n", sound.Name)
						saveSoundFunc(sound.ID, sound.Name)
					}
				}
			} else if *recvMsg.Type == "GUILD_SOUNDBOARD_SOUND_CREATE" || *recvMsg.Type == "GUILD_SOUNDBOARD_SOUND_UPDATE" {
				json.NewEncoder(os.Stdout).Encode(recvMsg)
				fetchSoundboardSounds()
			} else if *recvMsg.Type == "GUILD_SOUNDBOARD_SOUND_DELETE" {
				json.NewEncoder(os.Stdout).Encode(recvMsg)
				fetchSoundboardSounds()
			} else if *recvMsg.Type == "VOICE_STATE_UPDATE" {
				if !applyVoiceStateUpdate(&userIsInChannel, *dmd, discordClient.userID, guildID, channelID) {
					continue
				}

				// Refresh permission-sensitive controls only when our voice membership changes.
				updates := make([]SoundboardSoundWithOrdinal, 0)
				soundsMu.RLock()
				for i, sound := range sounds {
					updates = append(updates, SoundboardSoundWithOrdinal{
						ordinal:         i,
						SoundboardSound: sound,
					})
				}
				soundsMu.RUnlock()
				soundUpdates <- updates
			}
		}
		return nil, false
	}

	for {
		for i := 0; i < 5; i++ {
			err, isCritical := connectDiscordWebsocket()
			fmt.Fprintf(os.Stderr, "error occurred with discord's websocket: %v", err)
			if !isCritical {
				continue
			}
			panic(err)
		}
	}
}

func init() {
	clientID = os.Getenv("CLIENT_ID")
	clientSecret = os.Getenv("CLIENT_SECRET")
	authToken = os.Getenv("AUTH_TOKEN")
	soundsDir = os.Getenv("SOUNDS_DIR")
}
