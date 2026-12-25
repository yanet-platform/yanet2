//! The flags the build script takes from the compilation database.

#[path = "../build_flags.rs"]
#[allow(dead_code, reason = "the test uses one function of the build script's module")]
mod build_flags;

use std::path::PathBuf;

use build_flags::CFlags;

/// One entry of a compilation database: a source of the packet library
/// compiled with the options given.
fn entry(options: &str) -> String {
    format!(
        "[{{\"file\": \"lib/dataplane/packet/packet.c\", \"directory\": \".\", \
         \"output\": \"lib/dataplane/packet/libpacket.a.p/packet.c.o\", \"command\": \
         \"cc {options} -c lib/dataplane/packet/packet.c -o lib/dataplane/packet/libpacket.a.p/packet.c.o\"}}]"
    )
}

/// verifies that a check switched off behind the sanitizers switched on is
/// kept behind them: the shim of a sanitized build is checked as the
/// dataplane's C is, and no check more.
#[test]
fn test_parse_keeps_check_switched_off_after_sanitizers() {
    let database = entry("-fsanitize=address,undefined -fno-sanitize=alignment");

    let flags = CFlags::parse(PathBuf::new(), &database).unwrap();

    assert_eq!(
        ["-fsanitize=address,undefined", "-fno-sanitize=alignment"].as_slice(),
        flags.sanitizer_args()
    );
}
