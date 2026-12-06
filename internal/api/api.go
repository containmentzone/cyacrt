// Package api is the wire format between the cyac CLI and the daemon:
// JSON over HTTP on a unix socket.
//
// There is no authentication beyond the socket's file permissions (root
// only by default, or root and the daemon's --group). Expect that to
// change before the socket is ever exposed beyond the host.
//
// Boxes are defined by files in the conf dir (package conf); the API
// only reads them.
//
//	GET    /v1/boxes                 → []Box
//	POST   /v1/boxes/{name}/start    systemctl start cybox@<name>
//	POST   /v1/boxes/{name}/stop     systemctl stop cybox@<name>
//	PUT    /v1/boxes/{name}/route    Expose → Exposed
//	DELETE /v1/boxes/{name}/route
//	POST   /v1/boxes/{name}/exec     Exec, then 101 and raw terminal bytes both ways
//	POST   /v1/boxes/{name}/console  101, then the console log's tail and new output; input goes to the console
//	POST   /v1/boxes/{name}/reseed   Reseed; restarts the box if it runs
//	PUT    /v1/state/{kind}/{name}   State, from a workload's supervisor (root only)
//	GET    /v1/tokens[?box=<b>[&port=<p>]]  → []Token, those that open b (or its port p)
//	POST   /v1/tokens                NewToken → Token
//	POST   /v1/tokens/{id}/expire    Expire
//	DELETE /v1/tokens/{id}
//
// Errors come back as a non-2xx status with an Error body, except inside
// the exec and console streams.
package api

import "time"

const DefaultSocket = "/run/cyac/cyac.sock"

type Box struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	Network string `json:"network"`
	IP      string `json:"ip"`
	State   State  `json:"state"`
	Route   *Route `json:"route,omitempty"`
}

// State is what a box or service is doing, as its supervisor (the
// `cyac run` its unit runs) last said. Phase is one of the phases below;
// while it is Starting or Stopping, Op says what with, if anything takes
// long enough to say. A workload no supervisor has spoken for is Stopped,
// or Running if its runtime says so.
//
// A workload that failed to start, or whose cleanup failed, keeps the
// Error while it stops, until it next starts or the daemon restarts.
type State struct {
	Phase   string    `json:"phase"`
	Op      string    `json:"op,omitempty"`
	Runtime string    `json:"runtime,omitempty"` // once Running
	Error   string    `json:"error,omitempty"`
	Since   time.Time `json:"since,omitzero"` // when Phase or Op last changed
}

const (
	Stopped  = "stopped"
	Starting = "starting"
	Running  = "running"
	Stopping = "stopping"
)

// Ops, by the phase they come in.
const (
	OpSeeding   = "seeding"         // Starting: a first disk from the image
	OpReseeding = "reseeding"       // Starting: a new disk from the image
	OpResizing  = "resizing"        // Starting: a disk grows to its DiskSize=/DataSize=
	OpVolumes   = "filling volumes" // Starting: a data disk made, or new volumes filled
	OpBooting   = "booting"         // Starting: its network, then the runtime
	OpShutdown  = "shutting down"   // Stopping: the runtime stops it
	OpCleanup   = "cleaning up"     // Stopping: its runtime's and network's leftovers
)

type Route struct {
	Hosts  map[string]int `json:"hosts"`            // host → port in the box
	Public []string       `json:"public,omitempty"` // hosts that take no token
}

// BoxInfo is what a running box learns about itself, in
// /run/cyac/box.json: its names, and where the proxy serves its named
// ports. It holds no tokens.
type BoxInfo struct {
	Name     string             `json:"name"`
	Domain   string             `json:"domain"`   // the root domain
	Internal string             `json:"internal"` // its name in cyac's DNS
	Ports    map[string]BoxPort `json:"ports"`    // by name; none until exposed
}

// BoxPort is one exposed named port: the port in the box, and where the
// proxy serves it.
type BoxPort struct {
	Port int    `json:"port"`
	Host string `json:"host"`
	URL  string `json:"url"`
}

// Expose adds ports to the box's route, or changes them; the route's
// other ports stay as they are (DELETE the route, with ?port=<name>, to
// remove ports). Each named port answers at <name>.<box>.<root domain>.
// The image's default exposes (see box.Box.Expose) join the route if it
// doesn't have them yet.
//
// Public makes every port in Ports take no token at all: anyone may use
// them. Without it, they take a token again.
type Expose struct {
	Ports  map[string]int `json:"ports"`
	Public bool           `json:"public,omitempty"`
}

// Exposed answers Expose.
type Exposed struct {
	Hosts map[string]Host `json:"hosts"`
}

// Host is one exposed host: the port in the box, how many live tokens
// open it, and whether it takes none.
type Host struct {
	Port   int  `json:"port"`
	Tokens int  `json:"tokens"`
	Public bool `json:"public,omitempty"`
}

// Token opens exposed hosts: every one of a tenant's boxes, or one box
// (Box), or one named port of it (Box and Port).
type Token struct {
	ID      int64     `json:"id"`
	Tenant  string    `json:"tenant"`
	Box     string    `json:"box,omitempty"`
	Port    string    `json:"port,omitempty"`
	Secret  string    `json:"secret"`
	Note    string    `json:"note,omitempty"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitzero"` // zero: never
	// Login is a link that logs a browser in with it.
	Login string `json:"login"`
	// Hosts are the exposed hosts it opens now, as URLs.
	Hosts []string `json:"hosts"`
}

// NewToken makes a token. A token for the whole tenant must name it; with
// a Box, Tenant is the default tenant if empty, the only one for now.
type NewToken struct {
	Tenant  string    `json:"tenant,omitempty"`
	Box     string    `json:"box,omitempty"`
	Port    string    `json:"port,omitempty"`
	Note    string    `json:"note,omitempty"`
	Expires time.Time `json:"expires,omitzero"` // zero: never
}

// Expire makes a token stop working at At (now, if zero); it stays listed
// until deleted.
type Expire struct {
	At time.Time `json:"at,omitzero"`
}

// Reseed seeds the box's disk again from its Image= on its next start,
// if that now names another image (a tag that moved), or always with
// Force. It overrides Root=keep.
type Reseed struct {
	Force bool `json:"force,omitempty"`
}

// Exec starts a command on a pty in the box. Rows and Cols set the initial
// terminal size. It runs as the image's login user, if it named one,
// unless Root is set.
type Exec struct {
	Args []string `json:"args"`
	Root bool     `json:"root,omitempty"`
	Rows uint16   `json:"rows,omitempty"`
	Cols uint16   `json:"cols,omitempty"`
	Term string   `json:"term,omitempty"` // the client's $TERM
}

// ExecUpgrade is the Upgrade token for the exec stream.
const ExecUpgrade = "cyac-exec"

// ConsoleUpgrade is the Upgrade token for the console stream.
const ConsoleUpgrade = "cyac-console"

type Error struct {
	Error string `json:"error"`
}
