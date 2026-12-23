// The state of a list the GUI polls (Clusters Local, Clusters Peer, Clusters For Sale).
//
// "Loading" is only the time before the first answer. A poll in flight never puts a
// list back into loading: a list loaded empty stays "empty" across every refresh, a
// list with rows stays "list". Driving the body from the in-flight request flag (the
// former `!loading && list.length === 0`) swapped the empty message for an empty table
// at every poll, so the list of a user with no cluster flickered.
//
// loaded: the list has had its first answer (success or failure); kept true afterwards.
// items:  the list as the server last sent it (null or undefined counts as empty).
export const LIST_LOADING = 'loading'
export const LIST_EMPTY = 'empty'
export const LIST_ROWS = 'list'

export function listLoadState(loaded, items) {
  if (!loaded) {
    return LIST_LOADING
  }
  return Array.isArray(items) && items.length > 0 ? LIST_ROWS : LIST_EMPTY
}
