// Package lobby owns player identity, Join, Leave, seats, wait, live roster,
// and operator /settings writes.
package lobby

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"html/template"

	"github.com/KroniK907/grabbag/internal/platform/hub"
	"github.com/KroniK907/grabbag/internal/store"
	"github.com/KroniK907/grabbag/internal/ui"
)

const (
	// PlayerCookieName is the host-only cookie that identifies a roster player.
	PlayerCookieName = "grabbag_player"

	// DefaultSeatCap is the host seat limit until /settings or /setup changes it.
	DefaultSeatCap = 8

	cookieMaxAge = 30 * 24 * 60 * 60
	minSeatCap   = 1
	maxSeatCap   = 64
)

var (
	errNameRequired     = errors.New("lobby: display name is required")
	errNameTaken        = errors.New("lobby: display name is already in use")
	errPasswordMismatch = errors.New("lobby: admin password is incorrect")
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static/*
var staticFiles embed.FS

var pageTemplates = ui.MustParse(templateFiles, "templates/*.html")

// SettingsExtras is host-owned /settings state Lobby cannot import from games.
type SettingsExtras struct {
	GameIDs      []string
	LoadedGameID string
	GameSettings template.HTML
	AutoPause    bool
	// AutoPauseSkippedBy names the loaded game when it opts out of
	// auto-pause on seated disconnect. Empty when the setting applies.
	AutoPauseSkippedBy string
	LogLines           []string
}

// PhoneExtras is host-owned Start and game-picker chrome for the claim-host drawer.
type PhoneExtras struct {
	ShowStart       bool
	Started         bool
	Paused          bool
	AutoStart       bool
	GameIDs         []string
	LoadedGameID    string
	ShowGameLibrary bool
	Catalog         []CatalogEntry
	HelpPath        string
}

// BoardButton is a loaded-game link on the Lobby /board rail.
type BoardButton struct {
	Label string
	Path  string
}

// CatalogEntry is one compile-time game row for the host game library.
type CatalogEntry struct {
	ID          string
	Name        string
	Description string
	MinPlayers  int
	MaxPlayers  int
	PlayerLine  string
	Warning     string
	Loaded      bool
}

// BoardExtras is host-owned Lobby /board rail state Lobby cannot import from games.
type BoardExtras struct {
	LoadedGame      string
	LoadedGameID    string
	Buttons         []BoardButton
	ShowGameLibrary bool
	Catalog         []CatalogEntry
	HelpPath        string
}

// Config supplies host-owned password, cookie, and advertised join-URL policies.
type Config struct {
	AdminCookieName string
	Events          *hub.Hub
	Boot            string
	JoinURL         func(*http.Request) string
	PasswordMatches func(encodedHash, password string) bool
	SecureCookie    func(*http.Request) bool
	Notice          func(string)
	LogSinksChanged func(stdout, file bool)
	SettingsExtras  func(context.Context) SettingsExtras
	PhoneExtras     func(*http.Request, Player) PhoneExtras
	BoardExtras     func(*http.Request) BoardExtras
	Clock           func() time.Time
	StartRound      func(context.Context) error
	AfterDisconnect func(context.Context, Player)
	AfterRestore    func(context.Context, bool)
	// TenantChanged runs when a request changed what a shell shows, such as
	// Join, Leave, Stand, or the admin-only board switch. Host bumps its
	// tenant generation.
	TenantChanged func()
}

// Player is a live roster row.
type Player struct {
	ID                 string
	DisplayName        string
	AvatarSeed         string
	ClaimedHost        bool
	PendingDesignation bool
	Disconnected       bool
	Seated             bool
	Waiting            bool
	Ready              bool
}

// Lobby owns the live roster and its phone writes.
type Lobby struct {
	sql             *sql.DB
	adminCookieName string
	events          *hub.Hub
	boot            string
	joinURL         func(*http.Request) string
	passwordMatches func(encodedHash, password string) bool
	secureCookie    func(*http.Request) bool
	notice          func(string)
	logSinksChanged func(stdout, file bool)
	settingsExtras  func(context.Context) SettingsExtras
	phoneExtras     func(*http.Request, Player) PhoneExtras
	boardExtras     func(*http.Request) BoardExtras
	startRound      func(context.Context) error
	afterDisconnect func(context.Context, Player)
	afterRestore    func(context.Context, bool)
	tenantHook      func()
	live            *liveMem
	restoreMu       sync.Mutex
	restorePending  bool
	audioMu         sync.Mutex
	audioStatus     string
}

// New creates Lobby and its SQLite tables.
func New(db *store.DB, config Config) (*Lobby, error) {
	if db == nil || db.SQL() == nil {
		return nil, errors.New("lobby: nil store")
	}
	if config.AdminCookieName == "" {
		return nil, errors.New("lobby: empty admin cookie name")
	}
	if config.Events == nil {
		return nil, errors.New("lobby: nil event hub")
	}
	if config.PasswordMatches == nil {
		return nil, errors.New("lobby: nil password matcher")
	}
	if config.SecureCookie == nil {
		return nil, errors.New("lobby: nil secure-cookie policy")
	}
	room := &Lobby{
		sql:             db.SQL(),
		adminCookieName: config.AdminCookieName,
		events:          config.Events,
		boot:            config.Boot,
		joinURL:         config.JoinURL,
		passwordMatches: config.PasswordMatches,
		secureCookie:    config.SecureCookie,
		notice:          config.Notice,
		logSinksChanged: config.LogSinksChanged,
		settingsExtras:  config.SettingsExtras,
		phoneExtras:     config.PhoneExtras,
		boardExtras:     config.BoardExtras,
		startRound:      config.StartRound,
		afterDisconnect: config.AfterDisconnect,
		afterRestore:    config.AfterRestore,
		tenantHook:      config.TenantChanged,
		live:            newLiveMem(config.Clock),
	}
	if err := room.ensureSchema(); err != nil {
		return nil, err
	}
	if _, err := room.sql.Exec(`UPDATE roster SET disconnected = 1`); err != nil {
		return nil, fmt.Errorf("lobby: mark roster disconnected: %w", err)
	}
	if err := room.beginRestoreIfRoster(); err != nil {
		return nil, err
	}
	return room, nil
}

// Register adds Lobby-owned stream, partial, and phone write routes to mux.
func (l *Lobby) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /lobby/events", l.events.ServeHTTP)
	mux.Handle("GET /lobby/static/", StaticHandler())
	mux.HandleFunc("GET /lobby/partials/board-roster", l.boardRoster)
	mux.HandleFunc("GET /lobby/partials/phone", l.phoneBody)
	mux.HandleFunc("GET /lobby/presence", l.presence)
	mux.HandleFunc("GET /lobby/partials/theme", l.themeSync)
	mux.HandleFunc("GET /lobby/partials/notice-targets", l.noticeTargets)
	mux.HandleFunc("POST /lobby/join", l.join)
	mux.HandleFunc("POST /lobby/heartbeat", l.heartbeat)
	mux.HandleFunc("POST /lobby/ready", l.readyToggle)
	mux.HandleFunc("POST /lobby/reroll", l.reroll)
	mux.HandleFunc("POST /lobby/leave", l.leave)
	mux.HandleFunc("POST /lobby/wait", l.waitToggle)
	mux.HandleFunc("GET /settings", l.settings)
	mux.HandleFunc("GET /settings/log", l.settingsLog)
	mux.HandleFunc("GET /settings/log/tail", l.settingsLogTail)
	mux.HandleFunc("POST /settings/login", l.login)
	mux.HandleFunc("POST /settings/logout", l.logout)
	mux.HandleFunc("POST /settings/keep", l.keepRoom)
	mux.HandleFunc("POST /settings/clear-room", l.clearRoom)
	mux.HandleFunc("POST /settings/admin-only-board", l.setAdminOnlyBoard)
	mux.HandleFunc("POST /settings/open", l.openRoom)
	mux.HandleFunc("POST /settings/close", l.closeRoom)
	mux.HandleFunc("POST /settings/kick", l.kick)
	mux.HandleFunc("POST /settings/theme", l.toggleTheme)
	mux.HandleFunc("POST /settings/audio", l.setAudio)
	mux.HandleFunc("POST /settings/audio/test", l.testAudio)
	mux.HandleFunc("GET /settings/audio/status", l.audioStatusPartial)
	mux.HandleFunc("POST /board/audio", l.boardAudio)
	mux.HandleFunc("POST /settings/seat-cap", l.setSeatCap)
	mux.HandleFunc("POST /settings/hostname", l.setHostname)
	mux.HandleFunc("POST /settings/cycle-mode", l.setCycleMode)
	mux.HandleFunc("POST /settings/cycle", l.cycleSeated)
	mux.HandleFunc("POST /settings/fill-empty", l.setFillEmpty)
	mux.HandleFunc("POST /settings/auto-pause", l.setAutoPause)
	mux.HandleFunc("POST /settings/auto-start", l.setAutoStart)
	mux.HandleFunc("POST /settings/disconnect-after", l.setDisconnectAfter)
	mux.HandleFunc("POST /settings/kick-timeout", l.setKickTimeout)
	mux.HandleFunc("POST /settings/protect-host", l.setProtectHost)
	mux.HandleFunc("POST /settings/seat-disconnected-waiters", l.setSeatDisconnectedWaiters)
	mux.HandleFunc("POST /settings/reset-ready", l.setResetReady)
	mux.HandleFunc("POST /settings/log-stdout", l.setLogStdout)
	mux.HandleFunc("POST /settings/log-file", l.setLogFile)
	mux.HandleFunc("POST /settings/stand", l.hostStand)
	mux.HandleFunc("POST /settings/sit", l.hostSit)
	mux.HandleFunc("POST /settings/make-host", l.makeHost)
	mux.HandleFunc("POST /lobby/take-host", l.takeHost)
}

// Phone writes the Lobby phone tenant fragment. A live player cookie opens
// the in-room screen. Other requests get Join, with stale cookie details
// prefilled.
func (l *Lobby) Phone(w http.ResponseWriter, r *http.Request) {
	player, ok, err := l.PlayerFromRequest(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	if ok {
		view, err := l.phoneView(r, player)
		if err != nil {
			http.Error(w, "Could not read the room.", http.StatusInternalServerError)
			return
		}
		l.render(w, "room-body", view, http.StatusOK)
		return
	}
	l.writeJoin(w, r, "join-body", "", "", "", http.StatusOK)
}

// Board writes the Lobby board tenant fragment: left rail (QR, join URL,
// open/closed, seat and audience counts), seated tokens with the claimed host
// first, and the wait marquee. The join URL is the advertised hostname, or
// Config.JoinURL when none is stored.
func (l *Lobby) Board(w http.ResponseWriter, r *http.Request) {
	data, err := l.boardView(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	data.JoinURL = l.advertisedURL(r)
	l.render(w, "board-roster", data, http.StatusOK)
}

// Assets is lobby.js. The Lobby's styles are host chrome in live.css.
func (l *Lobby) Assets() ui.Assets {
	return ui.Assets{JS: []string{"/lobby/static/lobby.js?v=" + ui.AssetVersion}}
}

// Scenarios is the Lobby preview list. See the package func Scenarios.
func (l *Lobby) Scenarios() []ui.Scenario { return Scenarios() }

// NoticeTargets is the space-separated toast targets for the page r was
// sent from: board, host, seated, waiting, or audience.
func (l *Lobby) NoticeTargets(r *http.Request) string { return l.noticeTargetList(r) }

// AdminOnlyBoard reports the operator's admin-only board switch.
func (l *Lobby) AdminOnlyBoard(ctx context.Context) (bool, error) { return l.adminOnlyBoard(ctx) }

// Kicked reports a player cookie whose roster row is gone: the host kicked
// that phone or cleared the room.
func (l *Lobby) Kicked(r *http.Request) bool {
	state, ok := playerCookieFromRequest(r)
	if !ok || state.ID == "" {
		return false
	}
	_, live, err := l.PlayerFromRequest(r)
	return err == nil && !live
}

// tenantChanged records that this request changed what a shell shows. It
// bumps the host generation and asks the requesting shell to refetch with
// HX-Trigger. room also tells every shell on the room stream, for changes
// made from one page that other screens show.
func (l *Lobby) tenantChanged(w http.ResponseWriter, room bool) {
	if l.tenantHook != nil {
		l.tenantHook()
	}
	w.Header().Set("HX-Trigger", ui.TenantTrigger)
	if room {
		l.events.Publish("tenant")
	}
}

// finish ends a shell POST. htmx gets 204, and the shell acts on any
// HX-Trigger. A plain form post still gets a 303 to target.
func finish(w http.ResponseWriter, r *http.Request, target string) {
	if hxRequest(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// StaticHandler serves lobby.js and the rest of the Lobby's static/ files at
// /lobby/static/.
func StaticHandler() http.Handler {
	files, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic("lobby: embedded static directory is missing")
	}
	return http.StripPrefix("/lobby/static/", http.FileServerFS(files))
}

type boardData struct {
	ui.Chrome
	JoinURL          string
	Open             bool
	SeatCap          int
	SeatedCount      int
	AudienceCount    int
	Seated           []Player
	Waiting          []Player
	LoadedGame       string
	LoadedGameID     string
	Buttons          []BoardButton
	ShowGameLibrary  bool
	Catalog          []CatalogEntry
	LibraryReturn    string
	LibraryElementID string
	HelpPath         string
	RestorePending   bool
	RestoreNames     []string
	AdminLocked      bool
}

type settingsData struct {
	ui.Chrome
	Open               bool
	CycleSeats         bool
	FillEmpty          bool
	LogStdout          bool
	LogFile            bool
	AutoPause          bool
	AutoPauseSkippedBy string
	AutoStart          bool
	ProtectHost        bool
	SeatDisconnected   bool
	DisconnectAfter    int
	KickTimeout        int
	ResetReadyWhen     string
	SeatCap            int
	AdvertisedHostname string
	SeatCapError       string
	LoginError         string
	CanMakeHost        bool
	Players            []Player
	GameIDs            []string
	LoadedGameID       string
	GameSettings       template.HTML
	LiveKick           bool
	RestorePending     bool
	AdminOnlyBoard     bool
	StayOnSettings     bool
	Audio              audioView
}

type joinView struct {
	ui.Chrome
	DisplayName  string
	AvatarSeed   string
	ShowPassword bool
	Error        string
	Kicked       bool
}

type roomView struct {
	ui.Chrome
	Player
	HostPanel        bool
	TakeHost         bool
	TableFull        bool
	ShowStart        bool
	ShowReady        bool
	Started          bool
	Paused           bool
	AutoStart        bool
	GameIDs          []string
	LoadedGameID     string
	ShowGameLibrary  bool
	Catalog          []CatalogEntry
	LibraryReturn    string
	LibraryElementID string
	HelpPath         string
	BumpCandidates   []Player
	Players          []Player
	GameBody         template.HTML
	LiveKick         bool
	RestorePending   bool
	StayOnSettings   bool
}

func (l *Lobby) boardRoster(w http.ResponseWriter, r *http.Request) {
	l.Board(w, r)
}

func (l *Lobby) advertisedURL(r *http.Request) string {
	stored, err := readAdvertisedHostname(r.Context(), l.sql)
	if err == nil && stored != "" {
		return joinURLFromHostname(stored, l.fallbackJoinURL(r))
	}
	return l.fallbackJoinURL(r)
}

func (l *Lobby) fallbackJoinURL(r *http.Request) string {
	if l.joinURL == nil {
		return ""
	}
	return l.joinURL(r)
}

func (l *Lobby) boardView(r *http.Request) (boardData, error) {
	data, err := l.boardData(r.Context())
	if err != nil {
		return boardData{}, err
	}
	adminOnly, err := l.adminOnlyBoard(r.Context())
	if err != nil {
		return boardData{}, err
	}
	if l.boardExtras != nil {
		extra := l.boardExtras(r)
		data.LoadedGame = extra.LoadedGame
		data.LoadedGameID = extra.LoadedGameID
		data.Buttons = extra.Buttons
		data.ShowGameLibrary = extra.ShowGameLibrary
		data.Catalog = extra.Catalog
		data.HelpPath = extra.HelpPath
		if extra.ShowGameLibrary {
			data.LibraryReturn = "/board"
			data.LibraryElementID = "game-library-board"
		}
	}
	if adminOnly && !l.hasAdminCookie(r) {
		data.AdminLocked = true
		data.Seated = nil
		data.Waiting = nil
		data.SeatedCount = 0
		data.AudienceCount = 0
		data.RestorePending = false
		data.RestoreNames = nil
		data.ShowGameLibrary = false
		data.Catalog = nil
		data.HelpPath = ""
		return data, nil
	}
	data.RestorePending = l.RestorePending()
	data.Chrome = l.stampNotice(r, data.Chrome)
	return data, nil
}

func (l *Lobby) boardData(ctx context.Context) (boardData, error) {
	seated, err := l.listPlayers(ctx, `seated = 1 ORDER BY claimed_host DESC, rowid`)
	if err != nil {
		return boardData{}, err
	}
	waiting, err := l.listPlayers(ctx, `waiting = 1 ORDER BY wait_seq`)
	if err != nil {
		return boardData{}, err
	}
	everyone, err := l.listPlayers(ctx, `1 = 1 ORDER BY rowid`)
	if err != nil {
		return boardData{}, err
	}
	open, err := l.roomOpen(ctx)
	if err != nil {
		return boardData{}, err
	}
	var audience int
	if err := l.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM roster WHERE seated = 0`).Scan(&audience); err != nil {
		return boardData{}, fmt.Errorf("lobby: count audience: %w", err)
	}
	chrome, err := l.chrome(ctx, "GrabBag.gg board")
	if err != nil {
		return boardData{}, err
	}
	cap, err := readSeatCap(ctx, l.sql)
	if err != nil {
		return boardData{}, err
	}
	names := make([]string, 0, len(everyone))
	for _, p := range everyone {
		names = append(names, p.DisplayName)
	}
	return boardData{
		Chrome:        chrome,
		Open:          open,
		SeatCap:       cap,
		SeatedCount:   len(seated),
		AudienceCount: audience,
		Seated:        seated,
		Waiting:       waiting,
		RestoreNames:  names,
	}, nil
}

func (l *Lobby) phoneBody(w http.ResponseWriter, r *http.Request) {
	player, ok, err := l.PlayerFromRequest(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	if ok {
		view, err := l.phoneView(r, player)
		if err != nil {
			http.Error(w, "Could not read the room.", http.StatusInternalServerError)
			return
		}
		l.render(w, "room-inner", view, http.StatusOK)
		return
	}
	l.writeJoin(w, r, "join-inner", "", "", "", http.StatusOK)
}

func (l *Lobby) presence(w http.ResponseWriter, r *http.Request) {
	_, ok, err := l.PlayerFromRequest(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	if ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if _, hasCookie := playerCookieFromRequest(r); hasCookie {
		w.WriteHeader(http.StatusGone)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// PlayerFromRequest resolves player identity only from the player cookie.
func (l *Lobby) PlayerFromRequest(r *http.Request) (Player, bool, error) {
	state, ok := playerCookieFromRequest(r)
	if !ok || state.ID == "" {
		return Player{}, false, nil
	}
	player, err := scanPlayer(l.sql.QueryRowContext(
		r.Context(),
		playerSelect+` WHERE player_id = ?`,
		state.ID,
	).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Player{}, false, nil
	}
	if err != nil {
		return Player{}, false, fmt.Errorf("lobby: find player: %w", err)
	}
	l.attachLive(&player)
	return player, true, nil
}

func (l *Lobby) join(w http.ResponseWriter, r *http.Request) {
	if l.refusePending(w) {
		return
	}
	if _, ok, err := l.PlayerFromRequest(r); err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	} else if ok {
		l.tenantChanged(w, false)
		finish(w, r, "/")
		return
	}
	if err := r.ParseForm(); err != nil {
		l.joinError(w, r, "", "Could not read the form.", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("display_name"))
	if name == "" {
		l.joinError(w, r, name, "Name is required.", http.StatusBadRequest)
		return
	}

	staleCookie, _ := playerCookieFromRequest(r)
	avatarSeed := strings.TrimSpace(r.PostFormValue("avatar_seed"))
	if avatarSeed == "" {
		avatarSeed = staleCookie.AvatarSeed
	}
	result, err := l.addPlayer(
		r.Context(),
		name,
		avatarSeed,
		r.PostFormValue("admin_password"),
	)
	if err != nil {
		switch {
		case errors.Is(err, errNameRequired):
			l.joinError(w, r, name, "Name is required.", http.StatusBadRequest)
		case errors.Is(err, errNameTaken):
			l.joinError(w, r, name, "That name is already in use.", http.StatusConflict)
		case errors.Is(err, errPasswordMismatch):
			l.joinError(w, r, name, "Admin password is incorrect.", http.StatusUnauthorized)
		default:
			http.Error(w, "Could not join the room.", http.StatusInternalServerError)
		}
		return
	}

	state := playerCookie{
		ID:          result.player.ID,
		DisplayName: result.player.DisplayName,
		AvatarSeed:  result.player.AvatarSeed,
	}
	value, err := encodePlayerCookie(state)
	if err != nil {
		http.Error(w, "Could not join the room.", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, l.cookie(r, PlayerCookieName, value))
	if result.adminSessionID != "" {
		http.SetCookie(w, l.cookie(r, l.adminCookieName, result.adminSessionID))
	}
	l.events.Publish("roster")
	l.tenantChanged(w, false)
	finish(w, r, "/")
}

// joinError shows Join again with message. htmx only swaps a 2xx response,
// so an htmx request gets 200 and the error in the form.
func (l *Lobby) joinError(w http.ResponseWriter, r *http.Request, name, message string, status int) {
	if hxRequest(r) {
		status = http.StatusOK
	}
	l.writeJoin(w, r, "join-inner", name, "", message, status)
}

func (l *Lobby) leave(w http.ResponseWriter, r *http.Request) {
	if l.refusePending(w) {
		return
	}
	player, ok, err := l.PlayerFromRequest(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	if !ok {
		l.tenantChanged(w, false)
		finish(w, r, "/")
		return
	}
	if err := l.removePlayer(r.Context(), player.ID); err != nil {
		http.Error(w, "Could not leave the room.", http.StatusInternalServerError)
		return
	}
	l.events.Publish("roster")
	http.SetCookie(w, l.clearCookie(r, PlayerCookieName))
	l.tenantChanged(w, false)
	finish(w, r, "/")
}

type joinResult struct {
	player         Player
	adminSessionID string
}

func (l *Lobby) addPlayer(ctx context.Context, name, avatarSeed, password string) (joinResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return joinResult{}, errNameRequired
	}
	tx, err := l.sql.BeginTx(ctx, nil)
	if err != nil {
		return joinResult{}, fmt.Errorf("lobby: begin Join: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var nameExists int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM roster WHERE display_name = ? COLLATE NOCASE)`,
		name,
	).Scan(&nameExists); err != nil {
		return joinResult{}, fmt.Errorf("lobby: check display name: %w", err)
	}
	if nameExists != 0 {
		return joinResult{}, errNameTaken
	}

	var hostExists int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT EXISTS(SELECT 1 FROM roster WHERE claimed_host = 1)`,
	).Scan(&hostExists); err != nil {
		return joinResult{}, fmt.Errorf("lobby: check claimed host: %w", err)
	}

	claimHost := hostExists == 0 && password != ""
	if claimHost {
		var hash string
		if err := tx.QueryRowContext(ctx, `SELECT hash FROM admin_password WHERE id = 1`).Scan(&hash); err != nil {
			return joinResult{}, fmt.Errorf("lobby: read admin hash: %w", err)
		}
		if !l.passwordMatches(hash, password) {
			return joinResult{}, errPasswordMismatch
		}
	}

	playerID, err := newUUID()
	if err != nil {
		return joinResult{}, err
	}
	if avatarSeed == "" {
		avatarSeed, err = newRandomValue(16)
		if err != nil {
			return joinResult{}, fmt.Errorf("lobby: make avatar seed: %w", err)
		}
	}
	if err := l.fillWait(ctx, tx); err != nil {
		return joinResult{}, err
	}
	seated, waiting, waitSeq, err := seatOnJoin(ctx, tx, claimHost)
	if err != nil {
		return joinResult{}, err
	}
	player := Player{
		ID:          playerID,
		DisplayName: name,
		AvatarSeed:  avatarSeed,
		ClaimedHost: claimHost,
		Seated:      seated,
		Waiting:     waiting,
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO roster
			(player_id, display_name, avatar_seed, claimed_host, pending_designation, seated, waiting, wait_seq, disconnected)
		 VALUES (?, ?, ?, ?, 0, ?, ?, ?, 1)`,
		player.ID,
		player.DisplayName,
		player.AvatarSeed,
		player.ClaimedHost,
		boolToInt(seated),
		boolToInt(waiting),
		waitSeq,
	); err != nil {
		return joinResult{}, fmt.Errorf("lobby: insert roster player: %w", err)
	}

	result := joinResult{player: player}
	if claimHost {
		result.adminSessionID, err = newRandomValue(32)
		if err != nil {
			return joinResult{}, fmt.Errorf("lobby: make host-phone session: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO admin_session (id, kind) VALUES (?, 'host-phone')`,
			result.adminSessionID,
		); err != nil {
			return joinResult{}, fmt.Errorf("lobby: insert host-phone session: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO host_phone_session (player_id, session_id) VALUES (?, ?)`,
			player.ID,
			result.adminSessionID,
		); err != nil {
			return joinResult{}, fmt.Errorf("lobby: link host-phone session: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return joinResult{}, fmt.Errorf("lobby: commit Join: %w", err)
	}
	return result, nil
}

func (l *Lobby) removePlayer(ctx context.Context, playerID string) error {
	tx, err := l.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("lobby: begin Leave: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM admin_session
		 WHERE id IN (
			SELECT session_id FROM host_phone_session WHERE player_id = ?
		 )`,
		playerID,
	); err != nil {
		return fmt.Errorf("lobby: revoke host-phone session: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM roster WHERE player_id = ?`, playerID); err != nil {
		return fmt.Errorf("lobby: delete roster player: %w", err)
	}
	if err := l.fillWait(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("lobby: commit Leave: %w", err)
	}
	l.forgetLive(playerID)
	return nil
}

func (l *Lobby) openRoom(w http.ResponseWriter, r *http.Request) {
	if !l.requireAdmin(w, r) {
		return
	}
	if l.refusePending(w) {
		return
	}
	if err := l.setRoomOpen(r.Context(), true); err != nil {
		http.Error(w, "Could not open the room.", http.StatusInternalServerError)
		return
	}
	l.events.Publish("roster")
	l.writeSettingsOK(w, r)
}

func (l *Lobby) closeRoom(w http.ResponseWriter, r *http.Request) {
	if !l.requireAdmin(w, r) {
		return
	}
	if l.refusePending(w) {
		return
	}
	if err := l.setRoomOpen(r.Context(), false); err != nil {
		http.Error(w, "Could not close the room.", http.StatusInternalServerError)
		return
	}
	l.events.Publish("roster")
	l.writeSettingsOK(w, r)
}

func (l *Lobby) toggleTheme(w http.ResponseWriter, r *http.Request) {
	if !l.requireAdmin(w, r) {
		return
	}
	current, err := l.readTheme(r.Context())
	if err != nil {
		http.Error(w, "Could not read the theme.", http.StatusInternalServerError)
		return
	}
	next := ui.ThemeNeonDark
	if current == ui.ThemeNeonDark {
		next = ui.ThemeNeonLight
	}
	if err := l.setTheme(r.Context(), next); err != nil {
		http.Error(w, "Could not save the theme.", http.StatusInternalServerError)
		return
	}
	l.events.PublishData("theme", next)
	if r.Header.Get("HX-Request") == "true" {
		chrome, err := l.chrome(r.Context(), "GrabBag.gg settings")
		if err != nil {
			http.Error(w, "Could not read the theme.", http.StatusInternalServerError)
			return
		}
		l.render(w, "theme-toggle", chrome, http.StatusOK)
		return
	}
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (l *Lobby) themeSync(w http.ResponseWriter, r *http.Request) {
	chrome, err := l.chrome(r.Context(), "")
	if err != nil {
		http.Error(w, "Could not read the theme.", http.StatusInternalServerError)
		return
	}
	// Operator pages fetch the theme on every SSE open, including the first.
	w.Header().Set("X-GrabBag-Boot", l.boot)
	l.render(w, "theme-sync-node", chrome, http.StatusOK)
}

func (l *Lobby) chrome(ctx context.Context, title string) (ui.Chrome, error) {
	theme, err := l.readTheme(ctx)
	if err != nil {
		return ui.Chrome{}, err
	}
	return ui.Chrome{Title: title, Theme: theme}, nil
}

// Theme is the stored neon palette id.
func (l *Lobby) Theme(ctx context.Context) string {
	theme, err := l.readTheme(ctx)
	if err != nil {
		return ui.DefaultTheme
	}
	return theme
}

func (l *Lobby) readTheme(ctx context.Context) (string, error) {
	var theme string
	err := l.sql.QueryRowContext(ctx, `SELECT theme FROM room_state WHERE id = 1`).Scan(&theme)
	if err != nil {
		return "", fmt.Errorf("lobby: read theme: %w", err)
	}
	return ui.NormalizeTheme(theme), nil
}

func (l *Lobby) setTheme(ctx context.Context, theme string) error {
	theme = ui.NormalizeTheme(theme)
	if _, err := l.sql.ExecContext(ctx, `UPDATE room_state SET theme = ? WHERE id = 1`, theme); err != nil {
		return fmt.Errorf("lobby: update theme: %w", err)
	}
	return nil
}

func (l *Lobby) kick(w http.ResponseWriter, r *http.Request) {
	if !l.requireAdmin(w, r) {
		return
	}
	if l.refusePending(w) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Could not read the form.", http.StatusBadRequest)
		return
	}
	playerID := r.PostFormValue("player_id")
	if playerID == "" {
		http.Error(w, "Player is required.", http.StatusBadRequest)
		return
	}
	if err := l.removePlayer(r.Context(), playerID); err != nil {
		http.Error(w, "Could not kick the player.", http.StatusInternalServerError)
		return
	}
	l.emit("kick")
	l.events.Publish("roster")
	if hxRequest(r) {
		if strings.TrimPrefix(r.Header.Get("HX-Target"), "#") == "settings-knobs" {
			l.writeSettingsOK(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (l *Lobby) reroll(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Could not read the form.", http.StatusBadRequest)
		return
	}
	seed, err := newRandomValue(16)
	if err != nil {
		http.Error(w, "Could not reroll the avatar.", http.StatusInternalServerError)
		return
	}
	player, ok, err := l.PlayerFromRequest(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	if ok && l.refusePending(w) {
		return
	}
	name := strings.TrimSpace(r.PostFormValue("display_name"))
	if ok {
		if err := l.setAvatarSeed(r.Context(), player.ID, seed); err != nil {
			http.Error(w, "Could not reroll the avatar.", http.StatusInternalServerError)
			return
		}
		name = player.DisplayName
		l.events.Publish("roster")
	}
	value, err := encodePlayerCookie(playerCookie{
		ID:          player.ID,
		DisplayName: name,
		AvatarSeed:  seed,
	})
	if err != nil {
		http.Error(w, "Could not reroll the avatar.", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, l.cookie(r, PlayerCookieName, value))
	if !hxRequest(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if ok {
		l.phoneBody(w, r)
		return
	}
	l.writeJoin(w, r, "join-inner", name, seed, "", http.StatusOK)
}

func (l *Lobby) setAvatarSeed(ctx context.Context, playerID, seed string) error {
	if _, err := l.sql.ExecContext(
		ctx,
		`UPDATE roster SET avatar_seed = ? WHERE player_id = ?`,
		seed,
		playerID,
	); err != nil {
		return fmt.Errorf("lobby: reroll avatar: %w", err)
	}
	return nil
}

func (l *Lobby) waitToggle(w http.ResponseWriter, r *http.Request) {
	if l.refusePending(w) {
		return
	}
	player, ok, err := l.PlayerFromRequest(r)
	if err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	if ok && !player.Seated {
		if err := l.toggleWait(r.Context(), player); err != nil {
			http.Error(w, "Could not update the wait list.", http.StatusInternalServerError)
			return
		}
		l.events.Publish("roster")
	}
	l.phoneDone(w, r)
}

// phoneDone ends a Lobby phone POST. htmx gets the fresh #phone-inner. A
// plain form post gets a 303 to /.
func (l *Lobby) phoneDone(w http.ResponseWriter, r *http.Request) {
	if !hxRequest(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	l.phoneBody(w, r)
}

func (l *Lobby) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	cookie, err := r.Cookie(l.adminCookieName)
	if err != nil || cookie.Value == "" {
		http.Error(w, "Admin session required.", http.StatusUnauthorized)
		return false
	}
	var n int
	if err := l.sql.QueryRowContext(
		r.Context(),
		`SELECT COUNT(*) FROM admin_session WHERE id = ?`,
		cookie.Value,
	).Scan(&n); err != nil {
		http.Error(w, "Could not read the session.", http.StatusInternalServerError)
		return false
	}
	if n == 0 {
		http.Error(w, "Admin session required.", http.StatusUnauthorized)
		return false
	}
	return true
}

func (l *Lobby) setRoomOpen(ctx context.Context, open bool) error {
	tx, err := l.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("lobby: begin room open: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE room_state SET open = ? WHERE id = 1`, boolToInt(open)); err != nil {
		return fmt.Errorf("lobby: update room open: %w", err)
	}
	if open {
		if err := l.fillWait(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("lobby: commit room open: %w", err)
	}
	return nil
}

func (l *Lobby) toggleWait(ctx context.Context, player Player) error {
	if player.Seated {
		return nil
	}
	tx, err := l.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("lobby: begin wait-toggle: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if player.Waiting {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE roster SET waiting = 0, wait_seq = NULL WHERE player_id = ?`,
			player.ID,
		); err != nil {
			return fmt.Errorf("lobby: drop wait: %w", err)
		}
	} else {
		seq, err := nextWaitSeq(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE roster SET waiting = 1, wait_seq = ? WHERE player_id = ? AND seated = 0`,
			seq,
			player.ID,
		); err != nil {
			return fmt.Errorf("lobby: join wait: %w", err)
		}
		if err := l.fillWait(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("lobby: commit wait-toggle: %w", err)
	}
	return nil
}

func (l *Lobby) roomOpen(ctx context.Context) (bool, error) {
	var open int
	if err := l.sql.QueryRowContext(ctx, `SELECT open FROM room_state WHERE id = 1`).Scan(&open); err != nil {
		return false, fmt.Errorf("lobby: read room open: %w", err)
	}
	return open != 0, nil
}

func (l *Lobby) listPlayers(ctx context.Context, where string) ([]Player, error) {
	rows, err := l.sql.QueryContext(ctx, playerSelect+` WHERE `+where)
	if err != nil {
		return nil, fmt.Errorf("lobby: list roster: %w", err)
	}
	defer rows.Close()

	var players []Player
	for rows.Next() {
		player, err := scanPlayer(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("lobby: scan roster: %w", err)
		}
		l.attachLive(&player)
		players = append(players, player)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lobby: read roster: %w", err)
	}
	return players, nil
}

const playerSelect = `SELECT player_id, display_name, avatar_seed, claimed_host, pending_designation, disconnected, seated, waiting FROM roster`

func scanPlayer(scan func(dest ...any) error) (Player, error) {
	var player Player
	var claimed, pending, disconnected, seated, waiting int
	if err := scan(
		&player.ID,
		&player.DisplayName,
		&player.AvatarSeed,
		&claimed,
		&pending,
		&disconnected,
		&seated,
		&waiting,
	); err != nil {
		return Player{}, err
	}
	player.ClaimedHost = claimed != 0
	player.PendingDesignation = pending != 0
	player.Disconnected = disconnected != 0
	player.Seated = seated != 0
	player.Waiting = waiting != 0
	return player, nil
}

func seatOnJoin(ctx context.Context, tx *sql.Tx, claimHost bool) (seated bool, waiting bool, waitSeq any, err error) {
	if claimHost {
		return true, false, nil, nil
	}
	open, err := roomOpenTx(ctx, tx)
	if err != nil {
		return false, false, nil, err
	}
	if open {
		var roundActive, fillEmpty int
		if err := tx.QueryRowContext(ctx, `SELECT round_active, fill_empty FROM room_state WHERE id = 1`).Scan(&roundActive, &fillEmpty); err != nil {
			return false, false, nil, fmt.Errorf("lobby: read fill policy: %w", err)
		}
		if roundActive == 0 || fillEmpty != 0 {
			count, err := seatedCount(ctx, tx)
			if err != nil {
				return false, false, nil, err
			}
			cap, err := seatCapTx(ctx, tx)
			if err != nil {
				return false, false, nil, err
			}
			if count < cap {
				return true, false, nil, nil
			}
		}
	}
	seq, err := nextWaitSeq(ctx, tx)
	if err != nil {
		return false, false, nil, err
	}
	return false, true, seq, nil
}

func (l *Lobby) fillWait(ctx context.Context, tx *sql.Tx) error {
	open, err := roomOpenTx(ctx, tx)
	if err != nil {
		return err
	}
	if !open {
		return nil
	}
	var roundActive, fillEmpty int
	if err := tx.QueryRowContext(ctx, `SELECT round_active, fill_empty FROM room_state WHERE id = 1`).Scan(&roundActive, &fillEmpty); err != nil {
		return fmt.Errorf("lobby: read fill policy: %w", err)
	}
	if roundActive != 0 && fillEmpty == 0 {
		return nil
	}
	for {
		count, err := seatedCount(ctx, tx)
		if err != nil {
			return err
		}
		cap, err := seatCapTx(ctx, tx)
		if err != nil {
			return err
		}
		if count >= cap {
			return nil
		}
		var playerID string
		err = tx.QueryRowContext(
			ctx,
			`SELECT player_id FROM roster
			 WHERE waiting = 1
			   AND (disconnected = 0 OR (SELECT seat_disconnected_waiters FROM room_state WHERE id = 1) = 1)
			 ORDER BY wait_seq LIMIT 1`,
		).Scan(&playerID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lobby: next waiter: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE roster SET seated = 1, waiting = 0, wait_seq = NULL WHERE player_id = ?`,
			playerID,
		); err != nil {
			return fmt.Errorf("lobby: seat waiter: %w", err)
		}
		l.forgetReady(playerID)
	}
}

func roomOpenTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT open FROM room_state WHERE id = 1`).Scan(&open); err != nil {
		return false, fmt.Errorf("lobby: read room open: %w", err)
	}
	return open != 0, nil
}

func seatedCount(ctx context.Context, tx *sql.Tx) (int, error) {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM roster WHERE seated = 1`).Scan(&count); err != nil {
		return 0, fmt.Errorf("lobby: count seated: %w", err)
	}
	return count, nil
}

func nextWaitSeq(ctx context.Context, tx *sql.Tx) (int64, error) {
	var seq sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(wait_seq) FROM roster`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("lobby: next wait seq: %w", err)
	}
	if !seq.Valid {
		return 1, nil
	}
	return seq.Int64 + 1, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// writeJoin renders a Join template. seed overrides the avatar seed from the
// form or cookie, for a reroll whose new cookie the request does not carry.
func (l *Lobby) writeJoin(
	w http.ResponseWriter,
	r *http.Request,
	templateName string,
	submittedName string,
	seed string,
	message string,
	status int,
) {
	state, _ := playerCookieFromRequest(r)
	if submittedName != "" {
		state.DisplayName = submittedName
	}
	if seed == "" {
		seed = strings.TrimSpace(r.PostFormValue("avatar_seed"))
	}
	if seed == "" {
		seed = state.AvatarSeed
	}
	if seed == "" {
		var err error
		seed, err = newRandomValue(16)
		if err != nil {
			http.Error(w, "Could not make an avatar.", http.StatusInternalServerError)
			return
		}
	}
	state.AvatarSeed = seed
	var hostExists int
	if err := l.sql.QueryRowContext(
		r.Context(),
		`SELECT EXISTS(SELECT 1 FROM roster WHERE claimed_host = 1)`,
	).Scan(&hostExists); err != nil {
		http.Error(w, "Could not read the roster.", http.StatusInternalServerError)
		return
	}
	chrome, err := l.chrome(r.Context(), "Join GrabBag.gg")
	if err != nil {
		http.Error(w, "Could not read the room.", http.StatusInternalServerError)
		return
	}
	l.render(w, templateName, joinView{
		Chrome:       l.stampNotice(r, chrome),
		DisplayName:  state.DisplayName,
		AvatarSeed:   seed,
		ShowPassword: hostExists == 0,
		Error:        message,
		Kicked:       state.ID != "",
	}, status)
}

func (l *Lobby) cookie(r *http.Request, name, value string) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   cookieMaxAge,
		HttpOnly: true,
		Secure:   l.secureCookie(r),
		SameSite: http.SameSiteLaxMode,
	}
}

func (l *Lobby) clearCookie(r *http.Request, name string) *http.Cookie {
	c := l.cookie(r, name, "")
	c.MaxAge = -1
	return c
}

func (l *Lobby) render(w http.ResponseWriter, name string, data any, status int) {
	var body bytes.Buffer
	if err := pageTemplates.ExecuteTemplate(&body, name, data); err != nil {
		http.Error(w, "Could not render the page.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = body.WriteTo(w)
}

type playerCookie struct {
	ID          string `json:"id"`
	DisplayName string `json:"name"`
	AvatarSeed  string `json:"avatar"`
}

func playerCookieFromRequest(r *http.Request) (playerCookie, bool) {
	cookie, err := r.Cookie(PlayerCookieName)
	if err != nil {
		return playerCookie{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return playerCookie{}, false
	}
	var state playerCookie
	if err := json.Unmarshal(raw, &state); err != nil {
		return playerCookie{}, false
	}
	return state, true
}

func encodePlayerCookie(state playerCookie) (string, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return "", fmt.Errorf("lobby: encode player cookie: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func newUUID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("lobby: make player UUID: %w", err)
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[0:8] + "-" +
		encoded[8:12] + "-" +
		encoded[12:16] + "-" +
		encoded[16:20] + "-" +
		encoded[20:32], nil
}

func newRandomValue(length int) (string, error) {
	value := make([]byte, length)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func (l *Lobby) ensureSchema() error {
	_, err := l.sql.Exec(`
CREATE TABLE IF NOT EXISTS roster (
	player_id TEXT PRIMARY KEY CHECK (length(player_id) > 0),
	display_name TEXT NOT NULL COLLATE NOCASE UNIQUE CHECK (length(trim(display_name)) > 0),
	avatar_seed TEXT NOT NULL CHECK (length(avatar_seed) > 0),
	claimed_host INTEGER NOT NULL DEFAULT 0 CHECK (claimed_host IN (0, 1)),
	pending_designation INTEGER NOT NULL DEFAULT 0 CHECK (pending_designation IN (0, 1)),
	seated INTEGER NOT NULL DEFAULT 0 CHECK (seated IN (0, 1)),
	waiting INTEGER NOT NULL DEFAULT 0 CHECK (waiting IN (0, 1)),
	wait_seq INTEGER,
	CHECK (NOT (seated = 1 AND waiting = 1))
);
CREATE UNIQUE INDEX IF NOT EXISTS one_claimed_host
	ON roster(claimed_host)
	WHERE claimed_host = 1;
CREATE TABLE IF NOT EXISTS host_phone_session (
	player_id TEXT PRIMARY KEY REFERENCES roster(player_id) ON DELETE CASCADE,
	session_id TEXT NOT NULL UNIQUE REFERENCES admin_session(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS room_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	open INTEGER NOT NULL DEFAULT 0 CHECK (open IN (0, 1)),
	theme TEXT NOT NULL DEFAULT 'neon-dark'
);
INSERT OR IGNORE INTO room_state (id, open) VALUES (1, 0);
`)
	if err != nil {
		return fmt.Errorf("lobby: schema: %w", err)
	}
	for _, stmt := range []string{
		`ALTER TABLE roster ADD COLUMN seated INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE roster ADD COLUMN waiting INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE roster ADD COLUMN wait_seq INTEGER`,
		`ALTER TABLE roster ADD COLUMN disconnected INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN theme TEXT NOT NULL DEFAULT 'neon-dark'`,
		`ALTER TABLE room_state ADD COLUMN advertised_hostname TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE room_state ADD COLUMN seat_cap INTEGER NOT NULL DEFAULT 8`,
		`ALTER TABLE room_state ADD COLUMN cycle_seats INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN fill_empty INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN log_stdout INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN log_file INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN host_queue TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE room_state ADD COLUMN round_active INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN selected_game_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE room_state ADD COLUMN game_max_players INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN auto_pause INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN auto_start INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE room_state ADD COLUMN disconnect_after INTEGER NOT NULL DEFAULT 5`,
		`ALTER TABLE room_state ADD COLUMN kick_timeout INTEGER NOT NULL DEFAULT 60`,
		`ALTER TABLE room_state ADD COLUMN protect_host INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE room_state ADD COLUMN seat_disconnected_waiters INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN reset_ready TEXT NOT NULL DEFAULT 'switch'`,
		`ALTER TABLE room_state ADD COLUMN admin_only_board INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN audio_master_volume INTEGER NOT NULL DEFAULT 80`,
		`ALTER TABLE room_state ADD COLUMN audio_master_muted INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN audio_music_volume INTEGER NOT NULL DEFAULT 60`,
		`ALTER TABLE room_state ADD COLUMN audio_music_muted INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE room_state ADD COLUMN audio_effects_volume INTEGER NOT NULL DEFAULT 75`,
		`ALTER TABLE room_state ADD COLUMN audio_effects_muted INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := l.sql.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("lobby: schema: %w", err)
		}
	}
	if _, err := l.sql.Exec(`
UPDATE roster
SET seated = 1, waiting = 0, wait_seq = NULL
WHERE claimed_host = 1 AND seated = 0 AND waiting = 0;
`); err != nil {
		return fmt.Errorf("lobby: schema: %w", err)
	}
	if _, err := l.sql.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS wait_order
	ON roster(wait_seq)
	WHERE waiting = 1;
`); err != nil {
		return fmt.Errorf("lobby: schema: %w", err)
	}
	return nil
}
