# Register l3b fuzzing target
fuzzing_targets += {
  'l3b': {
    'source': files('l3b.c'),
    'deps': [
      lib_packet_dp_dep,
      lib_l3b_dp_dep,
      # The module resolves its trees through the generation zone.
      lib_dp_zone_dep,
    ],
  }
}
