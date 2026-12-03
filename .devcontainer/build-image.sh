#!/bin/bash
# Helper script to build the yanet2-dev base image for devcontainer
# This is a convenience wrapper around 'just dbuild-cnt'

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(dirname "$SCRIPT_DIR")"

echo "========================================="
echo "Building YANET Dev Container Image"
echo "========================================="
echo ""

# Change to the project root directory
cd "$PROJECT_ROOT"

# Check if just is available
if ! command -v just &> /dev/null; then
    echo "Error: 'just' is not installed."
    echo "Please install just: https://github.com/casey/just"
    exit 1
fi

echo "Building 'yanet2-dev:latest' image..."
echo "This may take several minutes on first build..."
echo ""

# Run the just command to build the dev container
just dbuild-cnt

echo ""
echo "========================================="
echo "Build complete!"
echo "========================================="
echo ""
echo "The 'yanet2-dev:latest' image is ready to use."
echo ""
echo "Next steps:"
echo "1. Open the project in VS Code"
echo "2. Press F1 and select: 'Dev Containers: Reopen in Container'"
echo ""
