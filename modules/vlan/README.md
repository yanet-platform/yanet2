# VLAN module

Use `ync vlan update -n NAME FILE` to publish a YAML document with one
field, `tci`. A nonzero unsigned 16-bit value inserts or replaces the outer
tag, including priority and drop eligibility. Zero removes one outer tag
and leaves untagged frames unchanged.

For example, place a module configured with `tci: 42` in a plain device's
output pipeline to tag frames before transmission. A later module in the
same chain sees the rewritten VLAN identifier.
