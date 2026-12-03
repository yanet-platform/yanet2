# CLAUDE.md Migration Plan

## Objective

Migrate specific sections from `CLAUDE.md.bak` into the current `CLAUDE.md` to enhance developer experience with Docker preference, coverage reporting, functional test details, pre-commit checklist, and common issues troubleshooting.

## Current Structure Analysis

| Section | Current Line | Description |
|---------|-------------|-------------|
| Project Overview | 5 | Project description |
| Build & Test Commands | 14 | Build/test commands |
| Architecture | 54 | Repository layout, data flow, modules |
| Coding Conventions | 199 | Go, Rust, C style guides |
| Commits & PRs | 280 | Commit format, PR guidelines |
| Agent Memory & Feedback | 293 | MEMORY.md format |
| Key Dependencies | 330 | Dependencies versions |

## Sections to Migrate

### 1. Explicit Docker Preference
**Source**: CLAUDE.md.bak "Essential Commands" header note  
**Target**: `## Build & Test Commands` (line 14) — prepend as important note

**Action**: Add after the ````bash` code block header:
```markdown
> **IMPORTANT**: Always prefer Docker commands (`just d*`) over native commands
> for consistent environment and dependencies.
```

**Why**: Docker-first approach ensures reproducible builds across all developer machines.

---

### 2. Coverage Command
**Source**: CLAUDE.md.bak `#### Coverage` (line 80-84)  
**Target**: `## Build & Test Commands` (after line 53, before Architecture section)

**Action**: Add new subsection in Build & Test Commands:
```markdown
### Coverage

```bash
just dcoverage    # Generate HTML coverage report in Docker
```
```

**Why**: Missing from current CLAUDE.md. Developers need easy access to coverage tooling.

---

### 3. Functional Tests Details
**Source**: CLAUDE.md.bak `#### Testing` → "Functional tests" section (lines 46-59)  
**Target**: `## Build & Test Commands` — enhance existing Testing section

**Current content** (lines 35-52):
```bash
# Run tests
make test                     # Go tests + meson tests (cleans go cache first)
make test-asan                # tests with address sanitizer
make test-tsan                # thread sanitizer (separate build-tsan dir)
make test-functional          # functional tests (requires QEMU/VM)
meson test -C build <name>    # run a single C test by name
go test ./modules/route/...   # run Go tests for a specific module
```

**Proposed enhancement**:
```bash
# Run tests
just dtest                     # Go tests + meson tests (Docker)
just test                      # Local equivalent
make test-asan                # tests with address sanitizer
make test-tsan                # thread sanitizer (separate build-tsan dir)
meson test -C build <name>    # run a single C test by name
go test ./modules/route/...   # run Go tests for a specific module

# Functional tests (QEMU-based integration tests)
cd tests/functional && make test              # Run all functional tests
cd tests/functional && make test-run TEST=X   # Run specific test by name
```

**Why**: Current uses `make test-functional` which is not documented here. Better to align with `just` commands and add specific test execution.

---

### 4. Pre-commit Checklist
**Source**: CLAUDE.md.bak `## Pre-commit Checklist` (lines 195-203)  
**Target**: After `## Commits & PRs` (after line 287)

**Content to add**:
```markdown
## Pre-commit Checklist

- [ ] Code formatted (`just dbloody` for C files)
- [ ] Linting clean (`just dtidy` for C files)
- [ ] All unit tests pass (`just dtest`)
- [ ] Functional tests pass (if modifying core functionality)
- [ ] No compiler warnings
- [ ] Documentation updated if needed
```

**Why**: Provides actionable checklist for developers before committing. Aligns with existing Code Quality tooling.

---

### 5. Common Issues and Fixes
**Source**: CLAUDE.md.bak `## Common Issues and Fixes` (lines 204-227)  
**Target**: New section after `## Key Dependencies` (after line 332)

**Content to add**:
```markdown
## Common Issues and Fixes

### Build Issues

```bash
# Clean rebuild
rm -rf build/
just dsetup

# Clear Go caches
just drun "go clean -modcache -cache"
```

### Functional Test Failures

```bash
# Debug with VM inspection
cd tests/functional && make debug-vm
```

### Code Quality Issues

```bash
# Fix all C formatting in a directory
just dbloody $(find path/to/dir -name "*.c" -o -name "*.h")
```
```

**Why**: Provides quick reference for troubleshooting common development issues.

---

## Implementation Order

| Step | Section | Complexity | Risk |
|------|---------|------------|------|
| 1 | Docker Preference | Low | None — prepend only |
| 2 | Coverage Command | Low | None — new subsection |
| 3 | Functional Tests Details | Medium | Moderate — modifies existing commands |
| 4 | Pre-commit Checklist | Low | None — new section after existing |
| 5 | Common Issues | Low | None — new section at end |

## Estimated Changes

- **Lines to add**: ~45-55 lines
- **Lines to modify**: ~8-12 lines (testing section enhancement)
- **Total impact**: Minimal — improves discoverability without breaking existing structure

## Verification

After migration, verify:
1. `grep -n "^##" CLAUDE.md` — section order remains logical
2. All `just d*` commands referenced in CLAUDE.md exist in `justfile`
3. Formatting remains consistent with existing style

## Files to Modify

- `/Users/moonug/projects/yanet/yanet2/CLAUDE.md`

## Non-Modified Files

- `CLAUDE.md.bak` — preserved for reference
