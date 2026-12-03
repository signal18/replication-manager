// a row that replicates from this cluster's master through a link (a child cluster's master, a
// CDC link, an app fed by a CDC link): shown right under the master with └→, in the table and in
// the cards, no extra column
function ChildMark({ row }) {
  return row?.isExternal || row?.isLinkRow ? (
    <span style={{ opacity: 0.6, marginRight: 4 }} title='replica of this cluster master through a link (child cluster, CDC link or app)'>
      └→
    </span>
  ) : null
}

export default ChildMark
