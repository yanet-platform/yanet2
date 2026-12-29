#pragma once

struct device_entry_ectx;

// Bind the runner for one resolved entry before workers see the generation.
void
device_entry_ectx_prepare(struct device_entry_ectx *entry);
