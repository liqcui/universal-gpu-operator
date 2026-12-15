// Package all registers every vendor adapter by importing it for side effects.
//
// cmd/manager and cmd/agent import this package once; no other code needs to know
// which vendors exist. Adding a vendor is a one-line change here (plus the
// adapter itself), which is the whole point of the registry design (ADR-0003).
package all

import (
	// Blank imports: each adapter calls vendors.Register in its init().
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/amd"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/ascend"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/intel"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/metax"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/nvidia"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/theader"
)
