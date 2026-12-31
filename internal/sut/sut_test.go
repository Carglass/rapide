package sut_test

import (
	"slices"
	"testing"

	"github.com/Carglass/rapide/internal/sut"
)

func TestEnviron(t *testing.T) {
	t.Parallel()
	environ := []string{"PATH=/bin", "HOME=/home/a", "LC_ALL=C", "DATABASE_URL=postgres://prod", "PORT=1"}
	set := []string{"PORT=4000"}
	cases := []struct {
		name    string
		inherit []string
		want    []string
	}{
		{"nil passes everything", nil, []string{"PATH=/bin", "HOME=/home/a", "LC_ALL=C", "DATABASE_URL=postgres://prod", "PORT=4000"}},
		{"names and patterns", []string{"PATH", "LC_*"}, []string{"PATH=/bin", "LC_ALL=C", "PORT=4000"}},
		{"empty passes nothing", []string{}, []string{"PORT=4000"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := sut.Environ(environ, c.inherit, set); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	if got := sut.Environ(nil, []string{}, nil); got == nil {
		t.Error("an empty environment must not be nil: exec would pass rapide's own")
	}
}
