import React from 'react'
import { Flex, Spinner } from '@chakra-ui/react'
import { LIST_LOADING, LIST_EMPTY, listLoadState } from '../../utility/listLoadState'

// The body of a polled list: a spinner until the first answer, then the empty state or the
// rows, never the spinner again on a refresh (see utility/listLoadState.js).
function ListLoadBody({ loaded, items, empty, children }) {
  const state = listLoadState(loaded, items)
  if (state === LIST_LOADING) {
    return (
      <Flex justify='center' py='6'>
        <Spinner size='md' />
      </Flex>
    )
  }
  if (state === LIST_EMPTY) {
    return empty
  }
  return children
}

export default ListLoadBody
