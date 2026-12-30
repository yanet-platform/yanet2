#pragma once

#include "lib/dataplane/module/module.h"

struct module *
new_module_fwstate();

struct module *
new_module_fwstate_receive(void);
