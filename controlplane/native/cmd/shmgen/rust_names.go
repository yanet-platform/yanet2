package main

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode"
)

// nameTypes gives the declarations of each Rust type their Go name.
//
// A type takes the last segment of its path followed by the names of its
// generic arguments: Join<A, B> is JoinAB, Lpm<4> is Lpm4.
// Types that would share a name take more segments of their paths, and a
// hash of their identity once their whole paths are taken, so a name
// changes only when it, or the name of one of its arguments, would be
// taken by another type. Roots named on the command line keep their names,
// and the payloads of tagged enums, which the emitter names after their
// enum, take part in no collision.
func (m *rustFrontend) nameTypes(fixed map[string]string) error {
	namer := &rustNamer{symbols: m.symbols, fixed: fixed, levels: map[string]int{}, hashed: map[string]bool{}}
	return namer.Assign(m.payloads)
}

// rustNamer names the Rust types that have declarations.
type rustNamer struct {
	symbols map[string][]*typeSymbol
	fixed   map[string]string
	// declarations maps a stable argument spelling back to its DWARF
	// identity, so nested types keep their explicit or disambiguated names.
	declarations map[string]string
	// levels holds how many segments of its path beyond the last a type's
	// name takes.
	levels map[string]int
	hashed map[string]bool
	// names holds the names of the current round.
	names map[string]string
}

// Assign names the types in rounds until no two take one name, and gives
// each declaration its type's name. The payloads take part in no
// collision.
func (m *rustNamer) Assign(payloads map[string]bool) error {
	for identity := range m.symbols {
		if spelling := namingIdentity(identity); spelling != identity {
			if m.declarations == nil {
				m.declarations = map[string]string{}
			}
			m.declarations[spelling] = identity
		}
	}
	for {
		m.names = map[string]string{}
		owners := map[string][]string{}
		for _, identity := range sortedKeys(m.symbols) {
			name := m.name(identity)
			if !payloads[identity] {
				owners[name] = append(owners[name], identity)
			}
		}
		collided := false
		for _, name := range sortedKeys(owners) {
			identities := owners[name]
			if len(identities) < 2 {
				continue
			}
			collided = true
			if !m.grow(identities) {
				return fmt.Errorf("%w: %s names Rust types %s", errInvalidRootName, name, strings.Join(identities, " and "))
			}
		}
		if !collided {
			for identity, labels := range m.symbols {
				for _, label := range labels {
					label.Name = m.names[identity]
				}
			}
			return nil
		}
	}
}

// grow lengthens the names of the types that share one, and reports
// whether any could change.
func (m *rustNamer) grow(identities []string) bool {
	grown := false
	for _, identity := range identities {
		if _, ok := m.fixed[identity]; ok || m.hashed[identity] {
			continue
		}
		path, _ := splitGeneric(identity)
		if m.levels[identity] < strings.Count(path, "::") {
			m.levels[identity]++
		} else {
			m.hashed[identity] = true
		}
		grown = true
	}
	return grown
}

// name returns the Go name of a Rust type that has declarations.
func (m *rustNamer) name(identity string) string {
	if name, ok := m.names[identity]; ok {
		return name
	}
	name, ok := m.fixed[identity]
	if !ok {
		spelling := namingIdentity(identity)
		path, arguments := splitGeneric(spelling)
		segments := strings.Split(path, "::")
		var builder strings.Builder
		for _, segment := range segments[len(segments)-1-m.levels[identity]:] {
			builder.WriteString(pascal(segment))
		}
		for _, argument := range arguments {
			builder.WriteString(m.argument(path, argument))
		}
		name = goIdentifier(builder.String())
		if m.hashed[identity] {
			digest := sha256.Sum256([]byte(spelling))
			name += fmt.Sprintf("%x", digest[:4])
		}
	}
	m.names[identity] = name
	return name
}

// namingIdentity preserves the original spelling of owned blocks in Go
// names and collision suffixes without changing DWARF lookup keys.
func namingIdentity(text string) string {
	const prefix = boxPath + "<"
	before, tail, found := strings.Cut(text, prefix)
	if !found {
		return text
	}
	// The SDK path must start a type, not end another crate's path.
	if before == "" || strings.ContainsAny(before[len(before)-1:], "<([,&; ") {
		if element, rest, ok := cutRustSlice(tail); ok && strings.HasPrefix(rest, ">") {
			return before + oldSlicePath + "<" + namingIdentity(element) + namingIdentity(rest)
		}
		return before + oldBoxPath + "<" + namingIdentity(tail)
	}
	return before + prefix + namingIdentity(tail)
}

// cutRustSlice consumes [T], but not [T; N]. An array nested inside T
// does not make the outer shape a fixed array.
func cutRustSlice(text string) (element, rest string, ok bool) {
	body, bracketed := strings.CutPrefix(text, "[")
	if !bracketed {
		return "", text, false
	}
	element, rest, closed := cutTopLevel(body, ']')
	_, _, fixed := cutTopLevel(element, ';')
	return element, rest, closed && !fixed
}

// argument names a generic argument as it is written in a Rust type name:
// a declared type by its Go name, an array by its length and element,
// anything else by the last path segment and its own arguments.
func (m *rustNamer) argument(parent, text string) string {
	text = strings.TrimSpace(text)
	if _, ok := m.symbols[text]; ok {
		return m.name(text)
	}
	if identity, ok := m.declarations[text]; ok {
		return m.name(identity)
	}
	if strings.HasPrefix(text, "[") && strings.HasSuffix(text, "]") {
		element, count, array := cutTopLevel(text[1:len(text)-1], ';')
		if array {
			return strings.TrimSpace(count) + m.argument("", element)
		}
		// A worker region keeps the PerWorkerSlice spelling.
		if parent == workerPath+"PerWorker" {
			return "Slice" + m.argument("", element)
		}
	}
	if text == "()" {
		return "Unit"
	}
	path, arguments := splitGeneric(text)
	var name strings.Builder
	name.WriteString(pascal(path[strings.LastIndex(path, "::")+1:]))
	for _, argument := range arguments {
		name.WriteString(m.argument(path, argument))
	}
	return name.String()
}

// splitGeneric splits a Rust type name into its path and the generic
// arguments it is written with.
func splitGeneric(name string) (string, []string) {
	start := strings.IndexByte(name, '<')
	if start < 0 || !strings.HasSuffix(name, ">") {
		return name, nil
	}
	return name[:start], splitTopLevel(name[start+1 : len(name)-1])
}

// pascal joins the letters and digits of a name, each run starting with
// an upper-case letter.
func pascal(name string) string {
	var builder strings.Builder
	upper := true
	for _, letter := range name {
		if !unicode.IsLetter(letter) && !unicode.IsDigit(letter) {
			upper = true
			continue
		}
		if upper {
			letter = unicode.ToUpper(letter)
			upper = false
		}
		builder.WriteRune(letter)
	}
	return builder.String()
}

// goIdentifier makes a name an exported Go identifier.
func goIdentifier(name string) string {
	if name == "" {
		return "Anonymous"
	}
	if name[0] >= '0' && name[0] <= '9' {
		return "X" + name
	}
	return name
}
