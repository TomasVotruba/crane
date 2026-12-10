package main

import (
	"reflect"
	"testing"
)

func TestNewCandidates(t *testing.T) {
	found := []candidate{
		{Repo: "acme/small", Stars: 600, Merged: 20},
		{Repo: "acme/quiet", Stars: 900, Merged: 3},
		{Repo: "Laravel/Framework", Stars: 30000, Merged: 90},
		{Repo: "firefly-iii/firefly-iii", Stars: 20000, Merged: 80},
		{Repo: "acme/big", Stars: 5000, Merged: 15},
	}
	listed := map[string]bool{"laravel/framework": true}

	got := newCandidates(found, listed, 15)

	want := []candidate{
		{Repo: "acme/big", Stars: 5000, Merged: 15},
		{Repo: "acme/small", Stars: 600, Merged: 20},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestStarQuery(t *testing.T) {
	if got, want := starQuery(500, 699, "2026-11-10"), "language:PHP stars:500..699 pushed:>=2026-11-10 fork:false archived:false"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := starQuery(5000, 0, "2026-11-10"), "language:PHP stars:>=5000 pushed:>=2026-11-10 fork:false archived:false"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
