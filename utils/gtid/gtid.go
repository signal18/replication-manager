// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package gtid

import (
	"fmt"
	"hash/crc64"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Gtid defines a GTID object
type Gtid struct {
	DomainID uint64 `json:"domainId"`
	ServerID uint64 `json:"serverId"`
	SeqNo    uint64 `json:"seqNo"`
}

// Identity is the origin of a GTID: the ServerID and the DomainID its SeqNo is counted for. A MySQL or Percona list (NewMySQLList)
// holds one entry per UUID (ServerID) and per tag of that UUID (DomainID, 0 without a tag), so the untagged transactions of a UUID,
// each of its tags and each other UUID are distinct identities. MariaDB lists are grouped by DomainID alone (Merge).
type Identity struct {
	ServerID uint64
	DomainID uint64
}

// Identity returns the identity of the entry.
func (g Gtid) Identity() Identity { return Identity{ServerID: g.ServerID, DomainID: g.DomainID} }

// List defines a slice of GTIDs
type List []Gtid

type lessFunc func(p1, p2 *Gtid) bool

// multiSorter implements the Sort interface, sorting the changes within.
type multiSorter struct {
	gtids []Gtid
	less  []lessFunc
}

// Sort sorts the argument slice according to the less functions passed to OrderedBy.
func (ms *multiSorter) Sort(gtids []Gtid) {
	ms.gtids = gtids
	sort.Sort(ms)
}

// OrderedBy returns a Sorter that sorts using the less functions, in order.
// Call its Sort method to sort the data.
func OrderedBy(less ...lessFunc) *multiSorter {
	return &multiSorter{
		less: less,
	}
}

// Len is part of sort.Interface.
func (ms *multiSorter) Len() int {
	return len(ms.gtids)
}

// Swap is part of sort.Interface.
func (ms *multiSorter) Swap(i, j int) {
	ms.gtids[i], ms.gtids[j] = ms.gtids[j], ms.gtids[i]
}

// Less is part of sort.Interface. It is implemented by looping along the
// less functions until it finds a comparison that is either Less or
// !Less. Note that it can call the less functions twice per call. We
// could change the functions to return -1, 0, 1 and reduce the
// number of calls for greater efficiency: an exercise for the reader.
func (ms *multiSorter) Less(i, j int) bool {
	p, q := &ms.gtids[i], &ms.gtids[j]
	// Try all but the last comparison.
	var k int
	for k = 0; k < len(ms.less)-1; k++ {
		less := ms.less[k]
		switch {
		case less(p, q):
			// p < q, so we have a decision.
			return true
		case less(q, p):
			// p > q, so we have a decision.
			return false
		}
		// p == q; try the next comparison.
	}
	// All comparisons to here said "equal", so just return whatever
	// the final comparison reports.
	return ms.less[k](p, q)
}

// NewList returns a slice of GTIDs from a string
// Usually it shouldn't be called directly
func NewList(s string) *List {
	gl := new(List)
	if s == "" {
		return gl
	}
	l := strings.Split(s, ",")
	for _, g := range l {
		gtid := NewGtid(g)
		*gl = append(*gl, *gtid)
	}
	return gl
}

// NewMySQLList returns the GTIDs of a MySQL GTID set (the text of gtid_executed or of Retrieved_Gtid_Set). Each UUID of the set gives one
// Gtid per group of intervals: the untagged group first when there is one, then each tag in the order of the text. ServerID is the CRC-64 of
// the upper-case UUID, DomainID is 0 for the untagged group and the CRC-64 of the upper-case tag for a tagged one, SeqNo is the upper endpoint
// of the highest interval of the group. An upper endpoint does not keep the gaps of a group (1-50:60-100 and 1-100 give the same Gtid).
func NewMySQLList(s string, crcTable *crc64.Table) *List {
	gl := new(List)
	if s == "" {
		return gl
	}

	var re = regexp.MustCompile(`\r\n|[\r\n\v\f\x{0085}\x{2028}\x{2029}]`)

	s = re.ReplaceAllString(s, "")
	l := strings.Split(strings.ReplaceAll(s, " ", ""), ",")
	for _, g := range l {
		*gl = append(*gl, newMySQLGtids(g, crcTable)...)
	}
	return gl
}

// NewGtid returns a new Gtid from a string
func NewGtid(s string) *Gtid {
	g := new(Gtid)
	e := strings.Split(s, "-")
	g.DomainID, _ = strconv.ParseUint(e[0], 10, 32)
	g.ServerID, _ = strconv.ParseUint(e[1], 10, 32)
	g.SeqNo, _ = strconv.ParseUint(e[2], 10, 64)
	return g
}

// NewMySQLGtid returns the Gtid of one element of a MySQL GTID set (a UUID and its intervals, see NewMySQLList). It returns a single
// Gtid: when the element has several groups (untagged and tagged intervals, or several tags) the first one, the untagged group when
// there is one. NewMySQLList returns all of them.
func NewMySQLGtid(s string, crcTable *crc64.Table) *Gtid {
	g := newMySQLGtids(s, crcTable)[0]
	return &g
}

// newMySQLGtids returns the Gtids of one element of a MySQL GTID set, at least one. An element with more than one interval or tag
// (uuid:1-50:60-100, uuid:1-100:tag:1-50, uuid:tag:1-5:other:1-3) is read by groups when it is made of intervals and tags only, each
// tag is followed by an interval and each upper endpoint fits in 64 bits. Every other element is read as it always was: uuid,
// uuid:interval or uuid:tag:interval.
func newMySQLGtids(s string, crcTable *crc64.Table) []Gtid {
	f := strings.Split(s, ":")
	if len(f) > 2 {
		if gs, ok := newMySQLGtidGroups(f, crcTable); ok {
			return gs
		}
	}
	return []Gtid{newMySQLGtidOneGroup(f, crcTable)}
}

// mysqlGtidGroup is the intervals of one UUID under one tag ("" for the untagged group): the upper endpoint of the highest one.
type mysqlGtidGroup struct {
	tag string // upper-case
	seq uint64
}

// newMySQLGtidGroups reads f (the colon-separated fields of an element: the UUID, then intervals and tags) by groups: the intervals
// before any tag are the untagged group, the intervals after a tag belong to it. It reports false for an element that is not made of
// intervals and tags, in which a tag occurrence has no interval, or in which an upper endpoint does not fit in 64 bits, so that such an
// element keeps its former reading.
func newMySQLGtidGroups(f []string, crcTable *crc64.Table) ([]Gtid, bool) {
	groups := make([]mysqlGtidGroup, 0, 2)
	cur := -1
	bare := false // the last tag occurrence has no interval yet
	for _, tok := range f[1:] {
		switch {
		case isMySQLGtidInterval(tok):
			if cur < 0 {
				groups = append(groups, mysqlGtidGroup{})
				cur = 0
			}
			upper := tok
			if k := strings.IndexByte(tok, '-'); k >= 0 {
				upper = tok[k+1:]
			}
			seq, err := strconv.ParseUint(upper, 10, 64)
			if err != nil {
				return nil, false
			}
			if seq > groups[cur].seq {
				groups[cur].seq = seq
			}
			bare = false
		case isMySQLGtidTag(tok):
			if bare {
				return nil, false
			}
			bare = true
			tag := strings.ToUpper(tok)
			cur = -1
			for k := range groups {
				if groups[k].tag == tag {
					cur = k
				}
			}
			if cur < 0 {
				groups = append(groups, mysqlGtidGroup{tag: tag})
				cur = len(groups) - 1
			}
		default:
			return nil, false
		}
	}
	if len(groups) == 0 || bare {
		return nil, false
	}
	serverID := crc64.Checksum([]byte(strings.ToUpper(f[0])), crcTable)
	gs := make([]Gtid, 0, len(groups))
	for _, g := range groups {
		gtid := Gtid{ServerID: serverID, SeqNo: g.seq}
		if g.tag != "" {
			gtid.DomainID = crc64.Checksum([]byte(g.tag), crcTable)
		}
		gs = append(gs, gtid)
	}
	return gs, true
}

// isMySQLGtidInterval tells whether s is an interval of a GTID set: a number, or two numbers joined by a dash.
func isMySQLGtidInterval(s string) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	if i == len(s) {
		return true
	}
	if s[i] != '-' {
		return false
	}
	i++
	j := i
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	return j > i && j == len(s)
}

// isMySQLGtidTag tells whether s is a GTID tag: a letter or an underscore, then letters, digits and underscores, 32 characters at most.
func isMySQLGtidTag(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// newMySQLGtidOneGroup is the reading of an element as a UUID with one interval, or one tag and one interval (f its colon-separated
// fields): the sequence is the upper endpoint of the interval, 1 without one.
func newMySQLGtidOneGroup(f []string, crcTable *crc64.Table) Gtid {
	var g Gtid
	seq := "1"
	if len(f) == 2 {
		if strings.Contains(f[1], "-") {
			e := strings.Split(f[1], "-")
			seq = e[1]
		} else {
			seq = f[1]
		}
		g.DomainID = 0
	} else if len(f) == 3 {
		if strings.Contains(f[2], "-") {
			e := strings.Split(f[2], "-")
			seq = e[1]
		} else {
			seq = f[2]
		}
		g.DomainID = crc64.Checksum([]byte(strings.ToUpper(f[1])), crcTable)
	}
	g.ServerID = crc64.Checksum([]byte(strings.ToUpper(f[0])), crcTable)
	g.SeqNo, _ = strconv.ParseUint(seq, 10, 64)
	//fmt.Fprintf(os.Stdout, "gniac new MySQL GTID : "+f[0]+" "+strconv.FormatUint(g.ServerID, 10))

	return g
}

// GetDomainIDs returns a slice of domain ID integers
func (gl List) GetDomainIDs() []uint64 {
	var d []uint64
	for _, g := range gl {
		d = append(d, g.DomainID)
	}
	return d
}

// GetServerIDs returns a slice of server ID integers
func (gl List) GetServerIDs() []uint64 {
	var d []uint64
	for _, g := range gl {
		d = append(d, g.ServerID)
	}
	return d
}

// GetSeqNos returns a slice of sequence integers
func (gl List) GetSeqNos() []uint64 {
	var d []uint64
	for _, g := range gl {
		d = append(d, g.SeqNo)
	}
	return d
}

// GetSeqNos returns a slice of sequence integers per domaine
func (gl List) GetSeqDomainIdNos(domainId uint64) []uint64 {
	var d []uint64
	for _, g := range gl {
		if g.DomainID == domainId {
			d = append(d, g.SeqNo)
		}
	}
	return d
}

// return the sequence of a sprecific domain
func (gl List) GetSeqServerIdNos(serverId uint64) uint64 {
	for _, g := range gl {
		if g.ServerID == serverId {
			return g.SeqNo
		}
	}
	return 0
}

// SprintOf is Sprint for a list that may be nil (a crash without an election GTID, a MySQL
// server whose MariaDB GTID position is not read): "" instead of a nil dereference.
func SprintOf(gl *List) string {
	if gl == nil {
		return ""
	}
	return gl.Sprint()
}

// Sprint returns a formatted GTID List string
func (gl List) Sprint() string {
	var sl []string
	for _, g := range gl {
		s := fmt.Sprintf("%d-%d-%d", g.DomainID, g.ServerID, g.SeqNo)
		sl = append(sl, s)
	}
	return strings.Join(sl, ",")
}

func (gl List) Equal(glcomp *List) bool {
	server := func(c1, c2 *Gtid) bool {
		return c1.ServerID < c2.ServerID
	}
	domain := func(c1, c2 *Gtid) bool {
		return c1.DomainID < c2.DomainID
	}
	OrderedBy(domain, server).Sort(gl)
	OrderedBy(domain, server).Sort(*glcomp)
	if gl.Sprint() == glcomp.Sprint() || strings.Contains(glcomp.Sprint()+",", gl.Sprint()+",") {
		return true

	}
	return false
}

// Merge groups the entries of two lists by DomainID alone, for MariaDB lists (one position per domain): it is used by the mydumper
// reseed of a MariaDB server. It returns a new list, in no defined order, and modifies neither operand. For each domain it keeps one
// entry: the LAST entry of the receiver with that domain, whatever its SeqNo (it is not a maximum over the receiver), replaced by an
// entry of glcomp only when that one has a strictly greater SeqNo, so that on equal SeqNo the receiver's entry, with its ServerID, is
// kept. Applied to MySQL or Percona lists it would merge every untagged UUID into one entry, and the same tag of different UUIDs:
// MergeByIdentity is the operation for those.
func (gl List) Merge(glcomp List) List {
	distinct := make(map[uint64]Gtid)
	for _, g := range gl {
		distinct[g.DomainID] = g
	}

	for _, g := range glcomp {
		if existing, ok := distinct[g.DomainID]; !ok || g.SeqNo > existing.SeqNo {
			distinct[g.DomainID] = g
		}
	}

	result := make(List, 0, len(distinct))
	for _, g := range distinct {
		result = append(result, g)
	}
	return result
}

// MergeByIdentity returns one entry per Identity: the highest SeqNo among all the entries of gl and glcomp that have that identity
// (a list normally holds an identity once, and an identity may be in only one of the two). The entries come in order of first
// appearance, gl first, as copies: neither operand is modified. Equal identities with equal SeqNo are the same entry, so no tie rule
// is needed. For MySQL and Percona lists, where an identity is a UUID and a tag; Merge groups by DomainID alone.
func (gl List) MergeByIdentity(glcomp List) List {
	merged := make(List, 0, len(gl)+len(glcomp))
	at := make(map[Identity]int, len(gl)+len(glcomp))
	for _, l := range [2]List{gl, glcomp} {
		for _, g := range l {
			if i, ok := at[g.Identity()]; ok {
				if g.SeqNo > merged[i].SeqNo {
					merged[i].SeqNo = g.SeqNo
				}
				continue
			}
			at[g.Identity()] = len(merged)
			merged = append(merged, g)
		}
	}
	return merged
}

// TransactionsBehind is how many transactions the position applied is behind the position
// read, domain by domain (a domain's sequence numbers count its transactions), summed over the
// domains both hold; a domain only one of them holds, or a position that is not a MariaDB GTID
// list (a PostgreSQL LSN), counts nothing. A link's lag in transactions.
func TransactionsBehind(read, applied string) int64 {
	have := map[uint64]uint64{}
	for _, g := range parseLoose(applied) {
		if g.SeqNo > have[g.DomainID] {
			have[g.DomainID] = g.SeqNo
		}
	}
	var n int64
	for _, g := range parseLoose(read) {
		if a, ok := have[g.DomainID]; ok && g.SeqNo > a {
			n += int64(g.SeqNo - a)
		}
	}
	return n
}

// parseLoose reads a MariaDB GTID list, skipping what is not domain-server-seq (NewGtid panics
// on it).
func parseLoose(s string) []Gtid {
	var out []Gtid
	for _, e := range strings.Split(s, ",") {
		f := strings.Split(strings.TrimSpace(e), "-")
		if len(f) != 3 {
			continue
		}
		d, err1 := strconv.ParseUint(f[0], 10, 32)
		sv, err2 := strconv.ParseUint(f[1], 10, 32)
		q, err3 := strconv.ParseUint(f[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		out = append(out, Gtid{DomainID: d, ServerID: sv, SeqNo: q})
	}
	return out
}
