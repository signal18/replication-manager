// a row that replicates from this cluster's master through a link (a child cluster's master, a
// CDC link, a replication running into this cluster from its parent): shown right under the master with └→, in the table's first column (where a server's ⋮ menu is) and in the cards, no extra column
function ChildMark({ row }) {
  return row?.isExternal || row?.isLinkRow ? (
    <span style={{ opacity: 0.6 }} title='replicates from this cluster master (child cluster or CDC link)'>
      └→
    </span>
  ) : null
}

export default ChildMark
