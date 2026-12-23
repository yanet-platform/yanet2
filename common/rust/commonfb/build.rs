use std::{env, process::Command};

fn main() -> std::io::Result<()> {
    println!("cargo::rerun-if-changed=../../commonfb/v1");
    let version = include_str!("../../commonfb/flatc-version").trim();
    let output = Command::new("flatc")
        .arg("--version")
        .output()
        .expect("failed to run flatc --version");
    assert_eq!(
        format!("flatc version {version}"),
        String::from_utf8_lossy(&output.stdout).trim()
    );

    let status = Command::new("flatc")
        .args(["--rust", "--gen-all", "-o"])
        .arg(env::var_os("OUT_DIR").unwrap())
        .arg("../../commonfb/v1/all.fbs")
        .status()?;
    assert!(status.success(), "flatc failed with {status}");
    Ok(())
}
