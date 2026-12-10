package main

// The blank imports link gateway-facing proto packages into the binary,
// so a target may spell their module or device methods.
//
// A module built outside this tree is configured through the descriptor
// set its instance entry names, with no bundle of its own. The ACL,
// fwstate and fwstate map packages are not linked here.
import (
	_ "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	_ "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	_ "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	_ "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
	_ "github.com/yanet-platform/yanet2/modules/decap/controlplane/decappb/v1"
	_ "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscppb/v1"
	_ "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	_ "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorpb/v1"
	_ "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64pb/v1"
	_ "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumppb/v1"
	_ "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	_ "github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
	_ "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	_ "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
)
