package cache

import (
	"context"
	"errors"
	"sort"
)

// Re-read each affected forward index at most once. The caller's tag
// mutation lease is checked both for business deletions and for every metadata
// write/rollback. The legacy per-key path preserves its prior contract.
func (c *Cache) finishEpochTagFlush(ctx context.Context, d Driver, required, reverse, missing, ghosts map[string][]string, live []string, fence uint64) error {
	forward := make(map[string]map[string]struct{})
	var backward []metadataUpdate
	mark := func(key, tag string) {
		group := forward[tag]
		if group == nil {
			group = make(map[string]struct{})
			forward[tag] = group
		}
		group[key] = struct{}{}
	}
	unbind := func(key string, tags []string) {
		for _, tag := range tags {
			mark(key, tag)
		}
		for _, tag := range reverse[key] {
			mark(key, tag)
		}
		if len(reverse[key]) > 0 {
			backward = append(backward, metadataUpdate{key: c.tagReverseKey(key), before: reverse[key]})
		}
	}
	for key, tags := range missing {
		unbind(key, tags)
	}
	for key, tags := range ghosts {
		for _, tag := range tags {
			mark(key, tag)
		}
	}
	var resultErr error
	for _, key := range live {
		deleted, err := c.deleteAtFenceContext(ctx, d, key, fence)
		if err != nil {
			resultErr = errors.Join(resultErr, err)
			continue
		}
		if deleted {
			unbind(key, required[key])
		}
	}
	tags := make([]string, 0, len(forward))
	for tag := range forward {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	updates := make([]metadataUpdate, 0, len(forward)+len(backward))
	for _, tag := range tags {
		members, err := c.tagMembersLockedContext(ctx, d, tag)
		if err != nil {
			return errors.Join(resultErr, err)
		}
		removals := forward[tag]
		remaining := make([]string, 0, len(members))
		for _, key := range members {
			if _, removed := removals[key]; !removed {
				remaining = append(remaining, key)
			}
		}
		if len(remaining) != len(members) {
			updates = append(updates, metadataUpdate{key: c.tagMetaKey(tag), before: members, after: remaining})
		}
	}
	sort.Slice(backward, func(i, j int) bool { return backward[i].key < backward[j].key })
	_, err := applyMetadataUpdatesContext(ctx, d, append(updates, backward...))
	return errors.Join(resultErr, err)
}
