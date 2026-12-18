package main

import (
	"errors"
	"slices"
)

type shuffleOperation struct {
	Kind     string
	URIs     []string
	Position int
	From     int
	Length   int
}

const (
	removeItems = "removing"
	writeItems  = "writing"
	moveRange   = "reordering"
	moveLocal   = "placing_local_files"
)

func planSourceShuffle(entries []playlistItem, target []int) []shuffleOperation {
	original := make([]int, len(entries))
	var kept, targetKept []int
	var removable []string
	seen := make(map[string]bool)
	positionalOnly := false
	for position, item := range entries {
		original[position] = position
		switch {
		case item.copyable():
			if !seen[item.URI] {
				seen[item.URI] = true
				removable = append(removable, item.URI)
			}
		case item.localFile():
			kept = append(kept, position)
		default:
			positionalOnly = true
		}
	}
	best := bestRangeMoves(original, target, moveRange)
	if positionalOnly || len(removable) == 0 {
		return best
	}
	for _, index := range target {
		if entries[index].Local {
			targetKept = append(targetKept, index)
		}
	}

	var removes []shuffleOperation
	for batch := range slices.Chunk(removable, playlistBatchSize) {
		removes = append(removes, shuffleOperation{Kind: removeItems, URIs: batch})
	}
	anchored := append(slices.Clone(removes), bestRangeMoves(kept, targetKept, moveLocal)...)
	var run []string
	for position, index := range target {
		if !entries[index].Local {
			run = append(run, entries[index].URI)
		}
		if entries[index].Local || len(run) == playlistBatchSize || position == len(target)-1 {
			if len(run) > 0 {
				end := position + 1
				if entries[index].Local {
					end--
				}
				anchored = append(anchored, shuffleOperation{Kind: writeItems, Position: end - len(run), URIs: run})
				run = nil
			}
		}
	}

	appended := planLocalBatches(entries, target, kept, removes, nil)
	// All source plans share the same final verification.
	// Each intermediate operation costs exactly one write.
	consider := func(candidate []shuffleOperation) {
		if len(candidate) < len(best) {
			best = candidate
		}
	}
	consider(anchored)
	consider(appended)
	if len(kept) > 0 {
		positions := make(map[int]int, len(kept))
		for i, id := range target {
			if entries[id].Local {
				positions[id] = i
			}
		}
		anchors, _ := chooseLocalAnchors(kept, targetKept, positions, len(target))
		options := []map[int]bool{nil}
		if len(anchors) > 0 {
			consider(planLocalBatches(entries, target, kept, removes, anchors))
			options = append(options, anchors)
		}
		for _, fixed := range options {
			for _, shortFirst := range []bool{false, true} {
				consider(planEarlyLocalMoves(entries, target, kept, removes, fixed, shortFirst))
			}
		}
		// Moving one contiguous group before inserting catalog batches can
		// put several locals in anchor order. Bound the cubic search to 2,600
		// candidate moves, and build a full plan only for a potential saving.
		if len(kept) <= 25 {
			for start := 0; start < len(kept)-1; start++ {
				for from := start + 1; from < len(kept); from++ {
					for end := from + 1; end <= len(kept); end++ {
						order := moveEntries(slices.Clone(kept), from, start, end-from)
						fixed, cost := chooseLocalAnchors(order, targetKept, positions, len(target))
						if len(removes)+1+cost >= len(best) {
							continue
						}
						move := shuffleOperation{Kind: moveLocal, From: from, Position: start, Length: end - from}
						prefix := append(slices.Clone(removes), move)
						consider(planLocalBatches(entries, target, order, prefix, fixed))
					}
				}
			}
		}
	}
	return best
}

// Anchors must occur in the same relative order in both playlists. Each
// anchor saves one local move but may split a catalog batch. Find the cheapest
// chain by counting batches between anchors and charging one move per skipped local.
func chooseLocalAnchors(current, target []int, positions map[int]int, total int) (map[int]bool, int) {
	type anchor struct {
		index, catalog, cost, previous int
	}
	rank := make(map[int]int, len(current))
	for i, id := range current {
		rank[id] = i
	}
	chain := make([]anchor, len(target)+2)
	chain[0].index = -1
	for i, id := range target {
		// Earlier locals don't count towards the catalog batch size.
		chain[i+1] = anchor{index: rank[id], catalog: positions[id] - i}
	}
	// The final sentinel accounts for the catalog tracks after the last anchor.
	chain[len(chain)-1] = anchor{index: len(current), catalog: total - len(current)}
	for i := 1; i < len(chain); i++ {
		next := &chain[i]
		next.cost = total + 1
		for j, prev := range chain[:i] {
			if prev.index >= next.index {
				continue
			}
			batches := (next.catalog - prev.catalog + playlistBatchSize - 1) / playlistBatchSize
			cost := prev.cost + batches + (i - j - 1)
			if cost < next.cost {
				next.cost, next.previous = cost, j
			}
		}
	}
	anchors := make(map[int]bool)
	for i := chain[len(chain)-1].previous; i > 0; i = chain[i].previous {
		anchors[current[chain[i].index]] = true
	}
	return anchors, chain[len(chain)-1].cost
}

func planLocalBatches(entries []playlistItem, target, kept []int, removes []shuffleOperation, anchors map[int]bool) []shuffleOperation {
	ops := slices.Clone(removes)
	current := slices.Clone(kept)
	var run []int
	// Insert each catalog run before its right anchor. Other locals stay
	// in the playlist until we move them beside their final successors.
	flush := func(position int) {
		for batch := range slices.Chunk(run, playlistBatchSize) {
			uris := make([]string, len(batch))
			for i, index := range batch {
				uris[i] = entries[index].URI
			}
			ops = append(ops, shuffleOperation{Kind: writeItems, Position: position, URIs: uris})
			current = slices.Insert(current, position, batch...)
			position += len(batch)
		}
		run = run[:0]
	}
	for _, index := range target {
		if anchors[index] {
			flush(slices.Index(current, index))
		} else if !entries[index].Local {
			run = append(run, index)
		}
	}
	flush(len(current))
	for position := len(target) - 1; position >= 0; position-- {
		index := target[position]
		if !entries[index].Local || anchors[index] {
			continue
		}
		from, before := slices.Index(current, index), len(current)
		if position+1 < len(target) {
			before = slices.Index(current, target[position+1])
		}
		if from+1 != before {
			ops = append(ops, shuffleOperation{Kind: moveLocal, From: from, Position: before, Length: 1})
			current = moveEntries(current, from, before, 1)
		}
	}
	return ops
}

// Build the shuffled suffix one batch at a time. Place each batch's local
// files immediately, which can avoid moves when a local already borders its batch.
func planEarlyLocalMoves(entries []playlistItem, target, kept []int, removes []shuffleOperation, anchors map[int]bool, shortFirst bool) []shuffleOperation {
	ops := slices.Clone(removes)
	current := slices.Clone(kept)
	// Try the partial batch first to vary where local files meet batch boundaries.
	// Count catalog entries since the last anchor to find that batch size.
	var runSize []int
	if shortFirst {
		runSize = make([]int, len(target)+1)
		for i, index := range target {
			if !anchors[index] {
				runSize[i+1] = runSize[i]
				if !entries[index].Local {
					runSize[i+1]++
				}
			}
		}
	}
	before := len(current)
	for end := len(target); end > 0; {
		if anchors[target[end-1]] {
			end--
			before = slices.Index(current, target[end])
			continue
		}
		limit := playlistBatchSize
		if shortFirst && runSize[end]%playlistBatchSize != 0 {
			limit = runSize[end] % playlistBatchSize
		}
		start := end
		var batch []int
		for start > 0 && !anchors[target[start-1]] {
			index := target[start-1]
			if !entries[index].Local {
				if len(batch) == limit {
					break
				}
				batch = append(batch, index)
			}
			start--
		}
		if len(batch) > 0 {
			slices.Reverse(batch)
			uris := make([]string, len(batch))
			for i, index := range batch {
				uris[i] = entries[index].URI
			}
			ops = append(ops, shuffleOperation{Kind: writeItems, Position: before, URIs: uris})
			current = slices.Insert(current, before, batch...)
			before += len(batch)
		}
		// Everything from before onward is already in final relative order.
		for i := end - 1; i >= start; i-- {
			if entries[target[i]].Local {
				from := slices.Index(current, target[i])
				if from+1 != before {
					ops = append(ops, shuffleOperation{Kind: moveLocal, From: from, Position: before, Length: 1})
					current = moveEntries(current, from, before, 1)
					if from > before {
						before++
					}
				}
			}
			before--
		}
		end = start
	}
	return ops
}

func bestRangeMoves(current, target []int, kind string) []shuffleOperation {
	forward := planRangeMoves(current, target, kind)
	anchored := planAroundUnchangedRuns(current, target, kind)
	if len(anchored) < len(forward) {
		return anchored
	}
	return forward
}

func planAroundUnchangedRuns(current, target []int, kind string) []shuffleOperation {
	if len(current) == 0 {
		return nil
	}
	rank := make(map[int]int, len(target))
	for position, id := range target {
		rank[id] = position
	}
	// Keep a longest subsequence already in target order, so no write is
	// spent on those entries. Each remaining move can carry an adjacent run.
	var tails []int
	previous := make([]int, len(current))
	for position, id := range current {
		index, _ := slices.BinarySearchFunc(tails, rank[id], func(tail, wanted int) int {
			return rank[current[tail]] - wanted
		})
		previous[position] = -1
		if index > 0 {
			previous[position] = tails[index-1]
		}
		if index == len(tails) {
			tails = append(tails, position)
		} else {
			tails[index] = position
		}
	}
	keep := make(map[int]bool, len(tails))
	for position := tails[len(tails)-1]; position >= 0; position = previous[position] {
		keep[current[position]] = true
	}

	current = slices.Clone(current)
	var moves []shuffleOperation
	for end := len(target) - 1; end >= 0; {
		if keep[target[end]] {
			end--
			continue
		}
		from := slices.Index(current, target[end])
		before := len(current)
		if end+1 < len(target) {
			before = slices.Index(current, target[end+1])
		}
		length := 1
		for from >= length && end >= length && !keep[target[end-length]] && current[from-length] == target[end-length] {
			length++
		}
		if from+1 != before {
			start := from + 1 - length
			moves = append(moves, shuffleOperation{Kind: kind, From: start, Position: before, Length: length})
			current = moveEntries(current, start, before, length)
		}
		end -= length
	}
	return moves
}

func planRangeMoves(current, target []int, kind string) []shuffleOperation {
	current = slices.Clone(current)
	var moves []shuffleOperation
	for position := 0; position < len(target); {
		if current[position] == target[position] {
			position++
			continue
		}
		from := position + slices.Index(current[position:], target[position])
		length := 1
		for from+length < len(current) && current[from+length] == target[position+length] {
			length++
		}
		moves = append(moves, shuffleOperation{Kind: kind, From: from, Position: position, Length: length})
		current = moveEntries(current, from, position, length)
		position += length
	}
	return moves
}

func moveEntries[T any](items []T, from, before, length int) []T {
	block := slices.Clone(items[from : from+length])
	items = slices.Delete(items, from, from+length)
	if before > from {
		before -= length
	}
	return slices.Insert(items, before, block...)
}

func (op shuffleOperation) apply(items []playlistItem) ([]playlistItem, error) {
	items = slices.Clone(items)
	switch op.Kind {
	case removeItems, writeItems:
		if len(op.URIs) == 0 || len(op.URIs) > playlistBatchSize {
			break
		}
		add := make([]playlistItem, 0, len(op.URIs))
		remove := make(map[string]bool)
		for _, uri := range op.URIs {
			item := playlistItem{URI: uri}
			if !item.copyable() {
				return nil, errors.New("invalid Spotify URI in shuffle plan")
			}
			add = append(add, item)
			remove[uri] = true
		}
		if op.Kind == removeItems {
			return slices.DeleteFunc(items, func(item playlistItem) bool { return item.copyable() && remove[item.URI] }), nil
		}
		if op.Position >= 0 && op.Position <= len(items) {
			return slices.Insert(items, op.Position, add...), nil
		}
	case moveRange, moveLocal:
		if op.Length > 0 && op.From >= 0 && op.From <= len(items)-op.Length &&
			op.Position >= 0 && op.Position <= len(items) &&
			(op.Position <= op.From || op.Position >= op.From+op.Length) {
			if op.Kind == moveLocal && slices.ContainsFunc(items[op.From:op.From+op.Length], func(item playlistItem) bool {
				return !item.localFile()
			}) {
				return nil, errors.New("invalid local-file move in shuffle plan")
			}
			return moveEntries(items, op.From, op.Position, op.Length), nil
		}
	}
	return nil, errors.New("invalid operation in shuffle plan")
}
