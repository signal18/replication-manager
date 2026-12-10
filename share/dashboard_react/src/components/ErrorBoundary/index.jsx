import React from 'react'
import { Box, Button, Code, Text } from '@chakra-ui/react'

// ErrorBoundary keeps a render error inside the part of the page it wraps: the part shows what
// failed and a retry, the rest of the dashboard stays up (a bad row of the servers table blanked
// the whole page, 03/12). resetKey: a change of it (the cluster shown) retries by itself.
class ErrorBoundary extends React.Component {
  constructor(props) {
    super(props)
    this.state = { error: null }
  }

  static getDerivedStateFromError(error) {
    return { error }
  }

  componentDidCatch(error, info) {
    console.error(`${this.props.name || 'A part of the page'} failed to render:`, error, info?.componentStack)
  }

  componentDidUpdate(prev) {
    if (this.state.error && prev.resetKey !== this.props.resetKey) {
      this.setState({ error: null })
    }
  }

  render() {
    if (!this.state.error) return this.props.children
    return (
      <Box p='3' borderWidth='1px' borderColor='red.300' borderRadius='md'>
        <Text color='red.500' fontWeight='600'>
          {this.props.name || 'This part of the page'} could not be shown.
        </Text>
        <Code display='block' whiteSpace='pre-wrap' fontSize='xs' my='2'>
          {String(this.state.error?.message || this.state.error)}
        </Code>
        <Button size='sm' onClick={() => this.setState({ error: null })}>
          Retry
        </Button>
      </Box>
    )
  }
}

export default ErrorBoundary
