package main

import (
	"net/http"
	"strings"
)

// caller is who a request came from, as the Gateway (or the relay on the
// remote path) asserts it. The Gateway strips every inbound X-Terra-* header
// before it resolves the caller, so these are never something a browser typed.
type caller struct {
	// delegated is an app token or an agent acting for a person: the
	// Delegate header on the local path, the composite "<user> via <app>"
	// Principal on the remote path, where the Delegate header is absent.
	delegated bool
	principal string
}

// system is the module itself (auto-start at boot); it is never delegated.
var systemCaller = caller{principal: "lab.stellaxia.workload"}

func callerFrom(r *http.Request) caller {
	principal := strings.TrimSpace(r.Header.Get("X-Terra-Principal"))
	return caller{
		delegated: strings.TrimSpace(r.Header.Get("X-Terra-Delegate")) != "" || strings.Contains(principal, " via "),
		principal: principal,
	}
}

// approvalRequired answers a delegated call that tried a T3 change directly
// (DD-43). The person's yes comes through Terra's approval door, which calls
// with the person's own credential and no delegate.
func approvalRequired(what string) error {
	return errf(403, "WORKLOAD_APPROVAL_REQUIRED",
		"%s changes what this node runs, so an app or agent cannot do it directly — it needs a person's approval (T3)", what)
}
