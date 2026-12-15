package api

import (
	"sort"

	"github.com/BSVanon/Anvil/internal/gossip"
)

const (
	maxMeshPrivateNodes        = 500
	maxPrivateTagsPerHeartbeat = 128
	maxPrivateNodeLinks        = 32
)

type MeshPrivateNode struct {
	Tag    string   `json:"tag"`
	Linked []string `json:"linked"`
}

type meshPrivateCensus struct {
	publish bool
	linked  map[string]map[string]struct{}
}

func newMeshPrivateCensus(s *Server, publish bool) *meshPrivateCensus {
	census := &meshPrivateCensus{publish: publish, linked: make(map[string]map[string]struct{})}
	if publish && s.gossipMgr != nil {
		census.add(s.identityPub, s.gossipMgr.PrivateCensusPeers())
	}
	return census
}

func (c *meshPrivateCensus) addHeartbeat(identity string, tags []string) {
	if c != nil && c.publish {
		c.add(identity, tags)
	}
}

func (c *meshPrivateCensus) add(identity string, tags []string) {
	if identity == "" {
		return
	}
	valid := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		if gossip.ValidCensusTag(tag) {
			valid[tag] = struct{}{}
		}
	}
	validTags := make([]string, 0, len(valid))
	for tag := range valid {
		validTags = append(validTags, tag)
	}
	sort.Strings(validTags)
	if len(validTags) > maxPrivateTagsPerHeartbeat {
		validTags = validTags[:maxPrivateTagsPerHeartbeat]
	}
	for _, tag := range validTags {
		identities := c.linked[tag]
		if identities == nil {
			identities = make(map[string]struct{})
			c.linked[tag] = identities
		}
		identities[identity] = struct{}{}
		if len(identities) > maxPrivateNodeLinks {
			largest := ""
			for candidate := range identities {
				if candidate > largest {
					largest = candidate
				}
			}
			delete(identities, largest)
		}
	}
}

func (c *meshPrivateCensus) addResponse(response map[string]interface{}) {
	if c == nil || !c.publish {
		return
	}
	tags := make([]string, 0, len(c.linked))
	for tag := range c.linked {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	count := len(tags)
	if len(tags) > maxMeshPrivateNodes {
		tags = tags[:maxMeshPrivateNodes]
	}
	nodes := make([]MeshPrivateNode, 0, len(tags))
	for _, tag := range tags {
		linkedSet := c.linked[tag]
		linked := make([]string, 0, len(linkedSet))
		for identity := range linkedSet {
			linked = append(linked, identity)
		}
		sort.Strings(linked)
		nodes = append(nodes, MeshPrivateNode{Tag: tag, Linked: linked})
	}
	response["private_count"] = count
	response["private_nodes"] = nodes
}
