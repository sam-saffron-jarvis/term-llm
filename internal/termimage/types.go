package termimage

import "image/color"

// Protocol identifies a terminal image rendering protocol/strategy.
type Protocol string

const (
	ProtocolAuto  Protocol = "auto"
	ProtocolKitty Protocol = "kitty"
	ProtocolITerm Protocol = "iterm"
	ProtocolSixel Protocol = "sixel"
	ProtocolANSI  Protocol = "ansi"
	ProtocolNone  Protocol = "none"
)

// Mode identifies the output surface the rendered image is destined for.
type Mode string

const (
	// ModeViewport is Bubble Tea viewport content. Results must be safe to line
	// clip and redraw; raw image upload escapes are returned separately in Upload.
	ModeViewport Mode = "viewport"
	// ModeScrollback is inline/scrollback terminal output. One-shot escape based
	// renderers are acceptable here.
	ModeScrollback Mode = "scrollback"
	// ModeOneShot is direct terminal output outside a redrawable viewport.
	ModeOneShot Mode = "oneshot"
)

const (
	DefaultMaxCols      = 80
	DefaultMaxRows      = 40
	DefaultCellWidthPx  = 10
	DefaultCellHeightPx = 20
)

// Request describes an image render request.
type Request struct {
	Path     string
	MaxCols  int
	MaxRows  int
	Mode     Mode
	Protocol Protocol

	// Background is used by text-based renderers when compositing transparent
	// pixels. If nil or transparent, a dark terminal-style fallback is used.
	Background color.Color

	// AllowEscapeUploads is reserved for callers that want to explicitly document
	// whether they can emit Upload out-of-band. Protocol selection currently uses
	// Protocol=ansi/none for text-only operation.
	AllowEscapeUploads bool

	// DirectPlacement enables the out-of-band Kitty compositor. ModeViewport
	// reserves cells only. ModeOneShot uploads the full scaled raster once;
	// later placements select visible rows using source coordinates.
	DirectPlacement bool

	// DeferANSI reserves preview rows without decoding pixels. Only for
	// viewports that fill visible rows using RenderViewportANSI.
	DeferANSI bool

	// SourceCache optionally keeps the last decoded native source across
	// resizes. It belongs to the chat, not the terminal or the global cache.
	SourceCache *SourceCache

	// CellWidthPx/CellHeightPx optionally override terminal cell pixel size.
	// When zero, the renderer tries to detect the size and falls back to 10x20.
	CellWidthPx  int
	CellHeightPx int
}

// Result is the normalized output shape returned by all rendering strategies.
type Result struct {
	Protocol Protocol

	// Upload contains terminal control bytes that must be emitted directly to the
	// terminal, outside any line-wrapping/slicing viewport content.
	Upload string
	// Place contains terminal control bytes that create/update the visible image
	// placement after Upload has completed. It is separate for redrawable viewport
	// integrations that need to gate placeholders until both transmit and
	// placement commands have been flushed.
	Place string
	// Display is safe for the requested output surface. For Kitty viewport mode it
	// is a placeholder grid, or empty for DirectPlacement. For ANSI it is ordinary ANSI text.
	Display string
	// Full is a one-shot convenience string equal to Upload + Place + Display.
	Full string

	WidthCells  int
	HeightCells int
	// CellHeightPx is the row stride of a direct Kitty upload in pixels.
	CellHeightPx int

	ImageID     uint32
	PlacementID uint32

	TextFallback string
	CacheKey     string
	Warnings     []string
}

// Environment captures terminal-related environment used for deterministic
// protocol selection. DefaultEnvironment reads these fields from os.Environ.
type Environment struct {
	Term          string
	TermProgram   string
	LCTerminal    string
	KittyWindowID string
	ColorTerm     string
	Tmux          string
	Screen        string
	Zellij        bool
	SSH           bool

	ForcedProtocol string
	Debug          bool
	DebugFile      string
}

// Strategy is the selected rendering adventure for a request/environment pair.
type Strategy struct {
	Protocol Protocol
	Name     string
	Warnings []string
}
