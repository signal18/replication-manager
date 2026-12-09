// TextForm's focus rule — zero dependencies (unit-testable standalone with `node`).
//
// The input takes the focus back only when the tree picker closes after being open; never at
// mount. A focus at mount scrolled the page to the last TextForm mounted, so a table whose cells
// were mounted again by a poll jumped to its end at every refresh (DATA_GRID.md, Columns).

// treeFocusAction is what the input does when the tree picker's open state is isOpen, having been
// open before (wasOpen): 'blur', 'focus', or null (nothing: a mount, or no change).
export function treeFocusAction(wasOpen, isOpen) {
  if (isOpen) return 'blur'
  return wasOpen ? 'focus' : null
}
