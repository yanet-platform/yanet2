package aclshm

import "fmt"

// Classifier selects the representation of both IP families of an ACL.
// The zero value uses the RFC tables.
type Classifier string

const (
	ClassifierRFC       Classifier = "rfc"
	ClassifierDAG       Classifier = "dag"
	ClassifierFieldmark Classifier = "fieldmark"
)

// Validate rejects an unknown classifier before allocating the module.
func (m Classifier) Validate() error {
	switch m {
	case "", ClassifierRFC, ClassifierDAG, ClassifierFieldmark:
		return nil
	default:
		return fmt.Errorf("unknown ACL classifier %q, expected rfc, dag or fieldmark", m)
	}
}

// Option configures the construction of an ACL.
type Option func(*buildOptions)

type buildOptions struct {
	Classifier Classifier
}

// WithClassifier selects the classifier for both address families.
func WithClassifier(classifier Classifier) Option {
	return func(options *buildOptions) {
		options.Classifier = classifier
	}
}
