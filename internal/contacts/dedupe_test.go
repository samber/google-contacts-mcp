package contacts

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

const (
	testEmailA    = "a@x.io"
	testStreetRue = "2 Rue"

	// dedupeLinearN is large enough that a quadratic merge takes seconds.
	dedupeLinearN = 10000
	// dedupeLinearBudget is generous for a linear merge of dedupeLinearN values
	// and far under what the quadratic one needs.
	dedupeLinearBudget = time.Second
)

// TestAppendNew_EqualityRuleAndOrder pins how values are compared and in which
// order they are kept: a value is added unless a value with the same key (and
// a non-empty one) is already there, in the existing list or earlier in the
// incoming one.
func TestAppendNew_EqualityRuleAndOrder(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		existing []Typed
		incoming []Typed
		key      func(Typed) string
		want     []Typed
		changed  bool
	}{
		{
			name:     "email ignores case and spaces",
			existing: []Typed{{Value: "Ada@Example.com"}},
			incoming: []Typed{{Value: "  ada@example.COM "}, {Value: "b@example.com"}},
			key:      emailKey,
			want:     []Typed{{Value: "Ada@Example.com"}, {Value: "b@example.com"}},
			changed:  true,
		},
		{
			name:     "duplicates inside incoming keep the first",
			incoming: []Typed{{Value: testEmailA, Type: "home"}, {Value: "A@X.io", Type: testTypeWork}, {Value: "c@x.io"}},
			key:      emailKey,
			want:     []Typed{{Value: testEmailA, Type: "home"}, {Value: "c@x.io"}},
			changed:  true,
		},
		{
			name:     "empty keys are skipped",
			existing: []Typed{{Value: " "}},
			incoming: []Typed{{Value: ""}, {Value: "  "}, {Value: testEmailA}},
			key:      emailKey,
			want:     []Typed{{Value: " "}, {Value: testEmailA}},
			changed:  true,
		},
		{
			name:     "phone compares digits only",
			existing: []Typed{{Value: "+33 6 12"}},
			incoming: []Typed{{Value: "+33612"}, {Value: "(33) 6-12"}, {Value: "0044"}},
			key:      phoneKey,
			want:     []Typed{{Value: "+33 6 12"}, {Value: "0044"}},
			changed:  true,
		},
		{
			name:     "phone without digit falls back to text",
			incoming: []Typed{{Value: "Home"}, {Value: " home "}, {Value: "work"}},
			key:      phoneKey,
			want:     []Typed{{Value: "Home"}, {Value: "work"}},
			changed:  true,
		},
		{
			name:     "website drops scheme, www and trailing slash",
			existing: []Typed{{Value: "https://www.linkedin.com/in/x/"}},
			incoming: []Typed{{Value: "http://LinkedIn.com/in/x"}, {Value: "linkedin.com/in/y//"}, {Value: "www.linkedin.com/in/y"}},
			key:      websiteKey,
			want:     []Typed{{Value: "https://www.linkedin.com/in/x/"}, {Value: "linkedin.com/in/y//"}},
			changed:  true,
		},
		{
			name:     "nothing new changes nothing",
			existing: []Typed{{Value: testEmailA}},
			incoming: []Typed{{Value: "A@x.io"}},
			key:      emailKey,
			want:     []Typed{{Value: testEmailA}},
			changed:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			before := append([]Typed(nil), tc.existing...)

			got, changed := appendNew(tc.existing, tc.incoming, tc.key)
			if !reflect.DeepEqual(got, tc.want) || changed != tc.changed {
				t.Errorf("appendNew = %v, %v; want %v, %v", got, changed, tc.want, tc.changed)
			}

			if !reflect.DeepEqual(tc.existing, before) {
				t.Errorf("existing was modified: %v, was %v", tc.existing, before)
			}
		})
	}
}

// TestAppendNew_Addresses pins the address key: formatted text lowercased with
// whitespace collapsed, else the joined components.
func TestAppendNew_Addresses(t *testing.T) {
	t.Parallel()

	existing := []Address{{Formatted: "1 Main  St,\nParis"}, {Street: testStreetRue, City: "Lyon"}}
	incoming := []Address{
		{Formatted: "1 main st, paris"},
		{Street: "2 rue", City: "LYON"},
		{Street: testStreetRue, City: "Nice"},
		{Formatted: "1 Main St, Paris", Type: testTypeWork},
		{Street: testStreetRue, City: "Nice", Type: testTypeWork},
	}
	want := []Address{existing[0], existing[1], {Street: testStreetRue, City: "Nice"}}

	got, changed := appendNew(existing, incoming, addressKey)
	if !reflect.DeepEqual(got, want) || !changed {
		t.Errorf("appendNew = %v, %v; want %v, true", got, changed, want)
	}
}

// TestAppendNew_LinearTime checks that merging many distinct values does not
// compare each one with all the others.
func TestAppendNew_LinearTime(t *testing.T) {
	t.Parallel()

	incoming := make([]Typed, 0, 2*dedupeLinearN)
	for i := range dedupeLinearN {
		v := fmt.Sprintf("user%d@example.com", i)
		incoming = append(incoming, Typed{Value: v}, Typed{Value: "  " + v})
	}

	start := time.Now()
	got, _ := appendNew(nil, incoming, emailKey)
	elapsed := time.Since(start)

	if len(got) != dedupeLinearN {
		t.Fatalf("kept %d values, want %d", len(got), dedupeLinearN)
	}

	if elapsed > dedupeLinearBudget {
		t.Errorf("merge of %d values took %v, want under %v", len(incoming), elapsed, dedupeLinearBudget)
	}
}
