package main

import "github.com/loaful/corex/internal/app"

// commandCaps is what each command the Operator's gate admits exercises in the
// control plane: one capability of app's closed set per command, which
// Authorize decides (internal/app/authorize.go). The table is the whole list:
// a command the gate admits with no entry, an entry naming a capability
// Authorize does not decide, and a capability no command names all fail
// TestEveryOperatorCommandMapsToOneCapability.
var commandCaps = map[string]app.Cap{
	"consult close":       app.CapHub,
	"consult list":        app.CapHub,
	"consult open":        app.CapHub,
	"endpoint close":      app.CapEndpointBind,
	"endpoint list":       app.CapEndpointBind,
	"endpoint open":       app.CapEndpointBind,
	"endpoint register":   app.CapTierUser,
	"endpoint report":     app.CapEndpointBind,
	"endpoint revoke":     app.CapTierUser,
	"endpoint run":        app.CapEndpointBind,
	"epic amend":          app.CapEpicAmend,
	"epic amend approve":  app.CapEpicAmend,
	"epic amend drop":     app.CapEpicAmend,
	"epic amend list":     app.CapEpicRead,
	"epic amend show":     app.CapEpicRead,
	"epic artifacts":      app.CapEpicRead,
	"epic close":          app.CapEpicClose,
	"epic delivery":       app.CapDeliveryClaim,
	"epic delivery-claim": app.CapDeliveryClaim,
	"epic diff":           app.CapEpicRead,
	"epic list":           app.CapEpicRead,
	"epic materialize":    app.CapEpicRead,
	"epic open":           app.CapEpicOpen,
	"epic revive":         app.CapEpicClose,
	"epic state":          app.CapEpicRead,
	"epic stop":           app.CapEpicClose,
	"hub add":             app.CapTierUser,
	"hub claim":           app.CapIntervention,
	"hub delivery":        app.CapIntervention,
	"hub escalate":        app.CapIntervention,
	"hub inbox":           app.CapHub,
	"hub notify":          app.CapHub,
	"hub remove":          app.CapTierUser,
	"hub reply":           app.CapHub,
	"hub send":            app.CapHub,
	"hub take":            app.CapEpicTake,
	"hub watch":           app.CapHub,
	"install remove":      app.CapTierUser,
	"install setup":       app.CapTierUser,
	"logs export":         app.CapObserve,
	"logs show":           app.CapObserve,
	"project appoint":     app.CapProject,
	"project dismiss":     app.CapProject,
	"project list":        app.CapProject,
	"project send":        app.CapProject,
	"stream panel":        app.CapObserve,
	"trust grant":         app.CapTierUser,
	"trust revoke":        app.CapTierUser,
	"trust root add":      app.CapTierUser,
	"trust root remove":   app.CapTierUser,
}
