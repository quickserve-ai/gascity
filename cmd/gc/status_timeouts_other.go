//go:build !windows

package main

import "time"

// statusProviderCallTimeoutDefault bounds one runtime-provider call made for a
// status read.
//
// Carry (ga-63pjp re-apply): upstream's 50ms budget tripped the bounded
// probe on this town's runtime, so `gc status` routinely degraded to
// partial output. 2s lets a healthy probe finish while still bounding a
// wedged one.
const statusProviderCallTimeoutDefault = 2 * time.Second

// statusObservationTimeoutDefault bounds the observation of one session for a
// status read.
const statusObservationTimeoutDefault = 750 * time.Millisecond
