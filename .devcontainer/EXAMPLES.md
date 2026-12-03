# Dev Container Configuration Examples

This file contains optional configuration snippets that you can add to `devcontainer.json` based on your development needs.

## Example 1: Adding additional mounts

If you need to access external directories from the devcontainer:

```json
"mounts": [
  "source=${localWorkspaceFolder},target=/yanet2,type=bind",
  "source=${localWorkspaceFolder}/.git,target=/yanet2/.git,type=bind,readonly",
  "source=${localEnv:HOME}/.ssh,target=/root/.ssh,type=bind,readonly"
]
```

## Example 2: Custom environment variables

Add project-specific environment variables:

```json
"containerEnv": {
  "GOCACHE": "/tmp/gocache",
  "GOMODCACHE": "/tmp/gomodcache",
  "RUST_BACKTRACE": "1",
  "RUST_LOG": "debug"
}
```

## Example 3: Additional extensions for testing

If you want more testing-related extensions:

```json
"extensions": [
  // ... existing extensions ...
  "hbenl.vscode-test-explorer",
  "littlefoxteam.vscode-python-test-adapter"
]
```

## Example 4: Lifecycle scripts

You can add additional lifecycle hooks:

```json
"postStartCommand": "echo 'Container started'",
"postAttachCommand": "echo 'Attached to container'",
"updateContentCommand": "git pull && git submodule update --init --recursive"
```

## Example 5: Docker Compose configuration

For more complex setups with multiple containers:

Create `docker-compose.yml`:

```yaml
version: '3.8'
services:
  app:
    image: yanet2-dev:latest
    volumes:
      - ..:/yanet2
    command: sleep infinity
    cap_add:
      - SYS_PTRACE
    security_opt:
      - seccomp:unconfined
    privileged: true
```

Then update `devcontainer.json`:

```json
{
  "name": "YANET Development Environment",
  "dockerComposeFile": "docker-compose.yml",
  "service": "app",
  "workspaceFolder": "/yanet2"
}
```

## Example 6: Workspace customization

Mount specific directories for faster builds:

```json
"workspaceMount": "source=${localWorkspaceFolder},target=/yanet2,type=bind",
"workspaceFolder": "/yanet2"
```

## Example 7: GPU and hardware access

If you need GPU access for DPDK testing:

```json
"hostRequirements": {
  "gpu": true
},
"runArgs": [
  "--cap-add=SYS_PTRACE",
  "--security-opt", "seccomp=unconfined",
  "--privileged",
  "--device=/dev/vfio",
  "--gpus", "all"
]
```

## Example 8: Resource limits

Set resource constraints for the container:

```json
"runArgs": [
  // ... other args ...
  "--memory", "8g",
  "--cpus", "4"
]
```

## Example 9: Network configuration

Use host networking for testing:

```json
"runArgs": [
  // ... other args ...
  "--network", "host"
]
```

## Example 10: Feature additions

Add devcontainer features:

```json
"features": {
  "ghcr.io/devcontainers/features/common-utils:2": {
    "installZsh": true,
    "installOhMyZsh": true,
    "upgradePackages": true
  },
  "ghcr.io/devcontainers/features/git:1": {
    "version": "latest"
  }
}
```

## Using Examples

To use any of these examples:

1. Copy the JSON snippet
2. Open `.devcontainer/devcontainer.json`
3. Paste into the appropriate section
4. Rebuild the container: `Dev Containers: Rebuild Container` in VS Code

For more information, see:
- https://code.visualstudio.com/docs/devcontainers/create-dev-container
- https://code.visualstudio.com/docs/devcontainers/reference
