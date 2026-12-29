//go:build alan_spec

package spectest

import "github.com/ssvlabs/ssv/networkconfig"

// specGloasForkEpoch is the epoch from which the spec's vectors are Gloas-era. The Alan vectors predate Gloas, so
// none is, whatever its slot: the fork stays unscheduled, as a vector's far-future slot would reach any scheduled
// epoch.
const specGloasForkEpoch = networkconfig.FarFutureEpoch
