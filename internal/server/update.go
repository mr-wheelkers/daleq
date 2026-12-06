package server

import (
	"fmt"

	"github.com/mr-wheelkers/daleq/internal/selfupdate"
)

// Updating the nodes of a cluster (`daleq cluster update`). The coordinator downloads the release's binary for
// every platform a node has, checks it and keeps it in its blob store. It holds the offer the user agreed to and
// hands each named node, with its sync answer, the release tag and the checksum of its binary, which is also the
// blob's name. The node takes that blob from the coordinator (it needs neither GitHub nor gh), checks it and
// replaces its own binary; its next syncs carry the new version. Nothing here starts by itself: without an offer
// no node is ever told to update.

// UpdateOffer is the update the user agreed to on the coordinator, for the nodes it names.
type UpdateOffer struct {
	ID    string            `json:"id"`              // one per `daleq cluster update`: a node tries an offer once
	Tag   string            `json:"tag"`             // the release (v1.2.3)
	Sums  map[string]string `json:"sums,omitempty"`  // asset → checksum, of the binaries in the coordinator's blob store
	Nodes []string          `json:"nodes,omitempty"` // the nodes to update
}

// UpdateOrder is what a node is told: install this release; its binary for you is the coordinator's blob SHA256.
type UpdateOrder struct {
	ID     string `json:"id"`
	Tag    string `json:"tag"`
	SHA256 string `json:"sha256"`
}

// The states of an UpdateReport.
const (
	UpdateStarted = "started" // the node is downloading and installing
	UpdateFailed  = "failed"  // it could not: Error says why, and its old binary is in place
	UpdateRefused = "refused" // the node's config.json says updates = "off"
	UpdateDone    = "done"    // installed; the node's version says the same
)

// UpdateReport is a node's news about the last update order it got. Success needs none: the node's version says so.
type UpdateReport struct {
	ID    string `json:"id"`
	Tag   string `json:"tag"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// SetUpdate sets the offer nodes are handed with their syncs, or (nil, or one without a tag) withdraws it. The
// offer lives in memory: a coordinator that restarts has none, and nodes that were offline stay as they are.
func (d *Daemon) SetUpdate(o *UpdateOffer) error {
	if o != nil && o.Tag == "" {
		o = nil
	}
	if o != nil && !selfupdate.ValidTag(o.Tag) {
		return fmt.Errorf("%w: update: %q is not a release tag (v1.2.3)", ErrBadRequest, o.Tag)
	}
	if o != nil && o.ID == "" {
		return fmt.Errorf("%w: update: the offer has no id", ErrBadRequest)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.update = o
	if o == nil {
		d.Logf("update: no offer to nodes any more")
	} else {
		d.Logf("update: offering %s to %v", o.Tag, o.Nodes)
	}
	return nil
}

// updateForLocked is the order for node id, or nil: no offer, not a node it names, the coordinator's own node (the
// command updates this machine itself, last), a node that already runs that version, or a platform the release
// has no binary for.
func (d *Daemon) updateForLocked(info NodeInfo) *UpdateOrder {
	o := d.update
	if o == nil || info.ID == d.NodeID || info.Version == selfupdate.Version(o.Tag) {
		return nil
	}
	named := false
	for _, n := range o.Nodes {
		named = named || n == info.ID
	}
	sum := o.Sums[selfupdate.Asset(info.OS, info.Arch)]
	if !named || sum == "" {
		return nil
	}
	return &UpdateOrder{ID: o.ID, Tag: o.Tag, SHA256: sum}
}
