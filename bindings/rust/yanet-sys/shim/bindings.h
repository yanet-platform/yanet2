// Headers the SDK binds through bindgen.
//
// The same repository headers the C dataplane compiles against; the build
// script feeds bindgen the include directories and defines of the meson
// packet library target.
#pragma once

// The errno values the refusal of a commit hook carries.
#include <errno.h>

#include "common/lpm.h"
#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/line.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"
#include "lib/classify/rule_table.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include <rte_mbuf_core.h>

#include "yanet_build_config.h"

#include "dp_shim.h"
