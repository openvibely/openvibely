package computerassets

import "embed"

// Source contains the standalone desktop image build context for packaged apps.
//
//go:embed internal/computerrecording/*.go internal/computertransfer/*.go pkg/agenttools/*.go pkg/executionenv/*.go pkg/gitidentity/*.go pkg/toolschema/*.go cmd/computer/*.go packaging/computer/Dockerfile packaging/computer/*.sh packaging/computer/*.cjs packaging/computer/xfce/*.xml packaging/computer/SOURCE-OFFER.txt
var Source embed.FS
