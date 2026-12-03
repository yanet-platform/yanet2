# Quick Reference: Devcontainer

## Commands

```bash
# ONE-TIME SETUP (on host machine)
just dbuild-cnt              # Build the base image

# INSIDE DEVCONTAINER
just setup                  # Initialize build environment
just build                  # Build everything
just test                   # Run tests
just test-all               # Run all tests
make cli                    # Build CLI (Rust)
make dataplane              # Build dataplane (C/C++)
```

## Ports Forwarded

- 8080 - Web UI
- 9090 - Metrics
- 50051 - gRPC API

## Tools Installed

- Go 1.24.13, Rust stable, Clang 19, Meson, Just, Make

## Documentation

Full documentation: [.devcontainer/README.md](README.md)
