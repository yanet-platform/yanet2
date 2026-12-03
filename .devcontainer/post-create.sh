#!/bin/bash
set -e

echo "========================================="
echo "YANET Development Container Setup"
echo "========================================="
echo ""

# Color output
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

echo -e "${GREEN}Step 1: Checking installed tools${NC}"

# Check Go
if command -v go &> /dev/null; then
    GO_VERSION=$(go version | awk '{print $3}')
    echo -e "  ✓ Go: ${GO_VERSION}"
else
    echo -e "  ✗ Go not found"
fi

# Check Rust
if command -v rustc &> /dev/null; then
    RUST_VERSION=$(rustc --version)
    echo -e "  ✓ Rust: ${RUST_VERSION}"
else
    echo -e "  ✗ Rust not found"
fi

# Check C/C++ toolchain
if command -v clang-19 &> /dev/null; then
    CLANG_VERSION=$(clang-19 --version | head -n1)
    echo -e "  ✓ Clang: ${CLANG_VERSION}"
else
    echo -e "  ✗ Clang-19 not found"
fi

# Check meson
if command -v meson &> /dev/null; then
    MESON_VERSION=$(meson --version)
    echo -e "  ✓ Meson: ${MESON_VERSION}"
else
    echo -e "  ✗ Meson not found"
fi

# Check just
if command -v just &> /dev/null; then
    JUST_VERSION=$(just --version)
    echo -e "  ✓ Just: ${JUST_VERSION}"
else
    echo -e "  ✗ Just not found"
fi

# Check make
if command -v make &> /dev/null; then
    MAKE_VERSION=$(make --version | head -n1)
    echo -e "  ✓ Make: ${MAKE_VERSION}"
else
    echo -e "  ✗ Make not found"
fi

# Check protoc
if command -v protoc &> /dev/null; then
    PROTOC_VERSION=$(protoc --version)
    echo -e "  ✓ Protobuf: ${PROTOC_VERSION}"
else
    echo -e "  ✗ Protobuf not found"
fi

echo ""
echo -e "${GREEN}Step 2: Initializing git submodules${NC}"

# Safe directory for git
git config --global --add safe.directory /yanet2

# Initialize and update submodules
if [ -f .gitmodules ]; then
    git submodule update --init --recursive || {
        echo -e "${YELLOW}Warning: Some submodules failed to initialize${NC}"
        echo "You can run: git submodule update --init --recursive"
    }
    echo -e "  ✓ Submodules initialized"
else
    echo -e "  ℹ No .gitmodules found"
fi

echo ""
echo -e "${GREEN}Step 3: Checking build directories${NC}"

# Create build directory if it doesn't exist
if [ ! -d "build" ]; then
    echo -e "  ℹ Build directory not found. Run 'just setup' to create it."
else
    echo -e "  ✓ Build directory exists"
fi

echo ""
echo -e "${GREEN}Step 4: Environment configuration${NC}"

# Export build environment variables
export GOCACHE=/tmp/gocache
export GOMODCACHE=/tmp/gomodcache

echo -e "  ✓ GOCACHE: /tmp/gocache"
echo -e "  ✓ GOMODCACHE: /tmp/gomodcache"

echo ""
echo -e "${GREEN}========================================="
echo -e "Setup Complete!${NC}"
echo -e "${GREEN}=========================================${NC}"
echo ""
echo -e "${YELLOW}Quick Start Commands:${NC}"
echo ""
echo -e "  Setup development environment:"
echo -e "    ${GREEN}just setup${NC}"
echo ""
echo -e "  Build all components:"
echo -e "    ${GREEN}just build${NC}"
echo ""
echo -e "  Build in debug mode:"
echo -e "    ${GREEN}just build-debug${NC}"
echo ""
echo -e "  Run tests:"
echo -e "    ${GREEN}just test${NC}"
echo "    just test-all"
echo ""
echo -e "  Build CLI tools (Rust):"
echo -e "    ${GREEN}make cli${NC}"
echo ""
echo -e "  Build dataplane (C/C++):"
echo -e "    ${GREEN}make dataplane${NC}"
echo ""
echo -e "  Code quality checks:"
echo -e "    ${GREEN}just tidy <files>${NC}    # clang-tidy"
echo "    just bloody <files>   # clang-format"
echo ""
echo -e "  List all available commands:"
echo -e "    ${GREEN}just --list${NC}"
echo ""
echo -e "  Rebuild the devcontainer image:"
echo -e "    ${GREEN}just dbuild-cnt${NC}   # (run on host)"
echo ""
echo -e "${YELLOW}For more information, see .devcontainer/README.md${NC}"
echo ""
