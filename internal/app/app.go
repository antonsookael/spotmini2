// Package app is the Wails-bound application layer: it owns the window,
// the Spotify auth token, the global hotkeys, and every method exposed
// to the frontend. The Spotify HTTP calls themselves live in the
// playback package; this package decides when to make them and what to
// do with the results.
package app

import (
	"context"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.design/x/hotkey"

	"spotmini-gui/internal/hotkeys"
	"spotmini-gui/internal/logging"
	"spotmini-gui/internal/stats"
)

const (
	// Wide enough for a typical "Song - Artist" alongside the timer and
	// the five icons/buttons, which together take ~250px - at the old
	// 320 that left ~70px for the title, so almost anything ellipsized.
	// 440 fits most titles; past ~460 the extra width stops buying any.
	windowWidth = 440

	// The floor the OS enforces. Well below windowWidth so auto-fit can
	// shrink past the default when there's little to show - "Nothing
	// playing" hides the timer and icons and needs far less room.
	minWindowWidth = 150

	collapsedHeight = 50

	// Only the height a panel opens at before the frontend measures it
	// and calls SetPanelHeight with the real figure. Roughly the common
	// case, so the correction is usually invisible - panels size
	// themselves from here on, and this never needs bumping when a row
	// is added.
	defaultExpandedHeight = 375
)

// App holds the shared state behind every frontend-callable method.
//
// Each mutex guards only the fields grouped beneath it. They're separate
// rather than one big lock because these are touched by unrelated
// callers at unrelated times: hotkeys fire on their own goroutines (see
// watchHotkey) while the frontend calls in on another, so a single lock
// would have volume changes waiting on panel toggles.
type App struct {
	ctx context.Context

	tokenMu        sync.RWMutex
	accessToken    string
	refreshTok     string
	tokenExpiresAt time.Time
	// When the last refresh failed, so a broken one isn't retried on
	// every single request. See refresh.
	refreshFailedAt time.Time
	// What that refresh failed with: no connection and a login Spotify
	// turned down need opposite answers.
	refreshErr error

	// refreshMu serialises refreshes so a burst of rejected requests
	// spends one refresh token between them rather than one each. Kept
	// apart from tokenMu so the network call itself runs with no lock on
	// the fields every other caller is trying to read.
	refreshMu sync.Mutex

	// reauthMu guards the one-at-a-time re-login. A rejected token fails
	// every command at once, and without this each one would open its
	// own browser tab asking for consent.
	reauthMu      sync.Mutex
	reauthorizing bool
	// When the last re-login finished. Requests keep failing after one,
	// so without a record of having tried, every poll starts another -
	// which is a new browser tab every ten seconds, forever.
	reauthorizedAt time.Time

	// expandedPanel is "" when collapsed, otherwise "settings" or
	// "playlists" - only one can be open at a time, since they share
	// the same window-resize mechanism.
	panelMu       sync.Mutex
	expandedPanel string
	openedUpward  bool

	hotkeyMu      sync.Mutex
	hotkeyConfig  hotkeys.HotkeyConfig
	activeHotkeys map[string]*hotkey.Hotkey

	dragMu                sync.Mutex
	dragActive            bool
	dragNeedsCompensation bool
	dragWidth             int
	dragHeight            int

	volumeMu     sync.Mutex
	lastVolume   int
	lastVolumeAt time.Time
	// Presses that arrived while a change was in flight, folded together
	// rather than queued: five taps during a slow device revival should
	// be one write of +50, not five writes replayed seconds late.
	pendingDelta   int
	applyingVolume bool

	// Written once by checkForUpdate, read by GetUpdateInfo. Kept rather
	// than only announced: the check runs before the window exists, so
	// the event announcing it can land before anything is listening.
	updateMu   sync.Mutex
	updateInfo *UpdateInfo

	stats *stats.Service

	topMu    sync.Mutex
	topCache map[string]cachedTop

	// The desktop's way in on Linux; nil elsewhere and when the socket
	// couldn't be opened. See ipc_linux.go.
	ipc *ipcServer

	// The desktop's colours and popup placement, in popup mode. See
	// popup.go.
	desktopThemeMu sync.Mutex
	desktopTheme   DesktopTheme
}

// New returns an App ready to be handed to Wails. Everything that needs
// a live window or network access happens in startup instead.
func New() *App {
	return &App{
		activeHotkeys: make(map[string]*hotkey.Hotkey),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx

	// Before anything can read playback: every read is fed to it.
	a.stats = stats.Open()

	// A popup is placed afresh every time it opens; there's no strip
	// position to bring back.
	if !popupMode {
		a.restoreWindowPosition()
	}

	// Before the sign-in: a bar connecting early is told "signing in"
	// by the first read instead of finding no socket.
	a.startIPC()

	// Claimed out here rather than inside the goroutine below: the
	// frontend starts polling as soon as the page loads, which on a
	// first run is minutes before a browser login can have finished, so
	// there is a long window where its reads find no token. Whatever
	// runs first has to be the thing already holding the claim, or the
	// auth-failure path those reads take starts a second login against
	// this one - and two flows share the callback port, the PKCE
	// verifier and the state parameter, so the consent the user
	// actually completes comes back unrecognised and neither finishes.
	a.claimLaunchSignIn()

	go func() {
		if !a.launchSignIn() {
			return
		}

		go a.backfillHistoryLoop()

		// Started outside launchSignIn, which releases the claim as it
		// returns: this loop never returns, so releasing from in there
		// would leave a sign-in marked as running for the life of the
		// app, and nothing could ever replace a token that later went
		// bad.
		a.startTokenRefreshLoop()
	}()

	// Off the startup path on its own goroutine: it's a network call to
	// a third party, and nothing about the app should wait on GitHub
	// being reachable. Runs once per launch, which with autostart on
	// means once per login - the point at which a new build is worth
	// hearing about.
	go a.checkForUpdate()

	// Registration is deliberately not pinned to this goroutine: on
	// macOS golang.design/x/hotkey dispatches the CGEventTap setup onto
	// the main queue itself and attaches the source to CFRunLoopGetMain,
	// so events arrive no matter which goroutine called Register. That's
	// what lets SetHotkeyBinding re-register later from a Wails binding
	// call, which runs on a goroutine of its own.
	a.hotkeyConfig = hotkeys.LoadConfig()
	for _, action := range hotkeys.Actions {
		binding, _ := a.hotkeyConfig.Binding(action)
		if err := a.applyHotkey(action, binding); err != nil {
			// Worth recording: the usual cause is another app - or a
			// leftover copy of this one - already holding the combo,
			// which is otherwise indistinguishable from a dead hotkey.
			logging.Printf("Failed to register %s hotkey: %v", action, err)
		}
	}
}

// shutdown persists the window's position so the next launch can
// restore it.
func (a *App) shutdown(ctx context.Context) {
	a.saveWindowPosition()
	a.stopIPC()
}

// domReady runs once the window and its page are up. Anything that
// needs to see a real window belongs here rather than in startup, which
// Wails runs before there is one.
func (a *App) domReady(ctx context.Context) {
	if popupMode {
		// Stays hidden: togglePopupPanel shows it when a panel opens.
		// Prepared now all the same, while it is still unmapped, so it
		// comes up as a utility window at a sane size the first time.
		prepareNativeWindow(popupDefaultWidth, defaultExpandedHeight-collapsedHeight)
		a.startDesktopThemeWatch()
		return
	}
	if nativeStartHidden {
		prepareNativeWindow(windowWidth, collapsedHeight)
		runtime.WindowShow(a.ctx)
		// Restored again here, not just in startup, and only once the
		// window is showing: Wails centres it as the event loop starts,
		// and the window manager picks its own spot for a window as it
		// first appears - either would otherwise have the last word.
		a.restoreWindowPosition()
	}
	a.ensureOnScreen()
}
