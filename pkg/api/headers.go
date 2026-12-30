// Copyright 2026 JC-Lab
// SPDX-License-Identifier: EPL-2.0

package api

import "time"

// Internal HTTP header names shared by router, worker shim and the entry
// dispatcher worker. Externally supplied values for these headers MUST be
// stripped by the router before proxying.
const (
	// HeaderPage selects the target page worker inside a tenant worker pod.
	HeaderPage = "X-DuruPages-Page"
	// HeaderDeployment is the page's active deployment at lease issuance;
	// the shim lazy-loads / hot-updates based on it.
	HeaderDeployment = "X-DuruPages-Deployment"
	// HeaderLease carries the signed lease token (see workerauth.IssueLease);
	// the shim only forwards requests bearing a valid lease.
	HeaderLease = "X-DuruPages-Lease"
	// HeaderRequestID correlates proxied requests, runtime traces and usage
	// events. Also echoed on responses.
	HeaderRequestID = "X-DuruPages-Request-Id"
	// HeaderRefused is set on a shim's response when it did not serve the request,
	// and the router may send it to another pod.
	HeaderRefused = "X-DuruPages-Refused"
	// HeaderMoveOn is set on a shim's response when the pod is busy or leaving. The
	// router should not use the lease again, but let the controller choose a pod.
	HeaderMoveOn = "X-DuruPages-Move-On"
)

// LeaseIdle is for how long a router keeps a slot that it has no request for. A
// pod that leaves waits a little longer than that before it stops.
const LeaseIdle = 5 * time.Second
