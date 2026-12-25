// Package cobrowseclass holds the target classification rules shared by local
// and remote co-browse: what kind of field an element is (FieldCategory), what
// a typed value looks like (DetectValue), whether a control dismisses a consent
// banner (ConsentControl), and which of two classes is the stricter one.
//
// It is pure data and pure functions: no browser, no network, no logging. The
// in-page probe supplies a Descriptor; this package never sees a field value
// except through DetectValue, which returns detector names only.
//
// The keyword and consent lists are versioned data. Extend the lists, not the
// matchers, and bump RuleVersion when any rule here changes.
package cobrowseclass

import (
	"strings"
	"unicode"
)

// RuleVersion identifies the rules in this package. It travels with every
// refusal so a later reader knows which rules decided it.
const RuleVersion = "target-class-2"

// Class is how a remote co-browse action is treated.
type Class string

const (
	// ClassNavigate loads another page without acting on it.
	ClassNavigate Class = "navigate"
	// ClassFill changes only local page state and reveals nothing personal.
	ClassFill Class = "fill"
	// ClassPersonal enters or reveals personal information.
	ClassPersonal Class = "personal"
	// ClassUpload attaches a file.
	ClassUpload Class = "upload"
	// ClassSignIn enters a credential or signs in.
	ClassSignIn Class = "sign_in"
	// ClassCommit sends, submits, pays or deletes.
	ClassCommit Class = "commit"
)

// strictness orders the classes, least strict first. A class missing from this
// table is treated as stricter than all of them.
var strictness = map[Class]int{
	ClassNavigate: 0,
	ClassFill:     1,
	ClassPersonal: 2,
	ClassUpload:   3,
	ClassSignIn:   4,
	ClassCommit:   5,
}

// TargetClasses is what a node advertises: every class it can decide.
func TargetClasses() []Class {
	return []Class{ClassNavigate, ClassFill, ClassPersonal, ClassUpload, ClassSignIn, ClassCommit}
}

// Known reports whether c is a class this package defines.
func Known(c Class) bool {
	_, ok := strictness[c]
	return ok
}

// Stricter returns the stricter of two classes, which is how a disagreement
// between the server and the node resolves. An unknown class always wins, as
// commit: nothing this node does not understand is treated as harmless.
func Stricter(a, b Class) Class {
	ra, oka := strictness[a]
	rb, okb := strictness[b]
	switch {
	case !oka || !okb:
		return ClassCommit
	case ra >= rb:
		return a
	default:
		return b
	}
}

// Permitted reports whether class c may run without asking, given the classes
// the job payload allows. An unknown class, or one not listed, is refused.
func Permitted(c Class, allowed []Class) bool {
	if !Known(c) {
		return false
	}
	for _, a := range allowed {
		if a == c {
			return true
		}
	}
	return false
}

// Unresolved is the class of an action whose target could not be identified:
// commit for every action when the target cannot be verified.
func Unresolved(kind string) Class {
	return ClassCommit
}

// FieldClass maps a field category to the class of typing into it.
func FieldClass(c FieldCategory) Class {
	switch c {
	case CategoryNone:
		return ClassFill
	case CategoryCredential:
		return ClassSignIn
	case CategoryPayment, CategoryContact, CategoryIdentity, CategoryAddress:
		return ClassPersonal
	}
	// An unknown category may hide a credential or commit control.
	return ClassCommit
}

// Refusal is the payload of a refused action: the class it was given, what the
// target looked like, and the action fingerprint the server binds an approval
// to. It never carries a field value.
type Refusal struct {
	Class       Class       `json:"class"`
	Descriptor  *Descriptor `json:"descriptor,omitempty"`
	Fingerprint string      `json:"fingerprint"`
	RuleVersion string      `json:"rule_version"`
}

// NewRefusal builds a refusal with a bounded copy of the descriptor.
func NewRefusal(c Class, d *Descriptor, fingerprint string) Refusal {
	r := Refusal{Class: c, Fingerprint: fingerprint, RuleVersion: RuleVersion}
	if d != nil {
		b := d.Bounded()
		r.Descriptor = &b
	}
	return r
}

// MaxDescriptorRunes bounds every text field of a Descriptor that leaves the
// node.
const MaxDescriptorRunes = 200

func clip(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > MaxDescriptorRunes {
		return string(r[:MaxDescriptorRunes])
	}
	return s
}
