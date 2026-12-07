import React, { forwardRef, useRef } from 'react'
import {
  FormControl,
  FormLabel,
  FormErrorMessage,
  InputGroup,
  InputRightElement,
  useDisclosure,
  useMergeRefs,
  Input
} from '@chakra-ui/react'
import { HiEye, HiEyeOff } from 'react-icons/hi'
import RMIconButton from './RMIconButton'

const PasswordControl = forwardRef((props, ref) => {
  const { isOpen, onToggle } = useDisclosure()
  const inputRef = useRef(null)

  const mergeRef = useMergeRefs(inputRef, ref)
  // Keep the component's presentational props off the DOM <input> (used below for styling and the
  // error message); only real input attributes (value, id, onKeyDown, …) are spread onto Input.
  const { passwordError, inputClassName, labelClassName, errorMessage, className, noControl, onChange, ...inputProps } = props
  const onClickReveal = () => {
    onToggle()
    if (inputRef.current) {
      inputRef.current.focus({ preventScroll: true })
    }
  }

  // The reveal button comes AFTER the input in the DOM: Tab from the username field must reach the
  // password field first, then the button (a user could not tab from username to password).
  const content = (
    <InputGroup>
        <Input
          id='password'
          ref={mergeRef}
          name='password'
          onChange={props.onChange}
          type={isOpen ? 'text' : 'password'}
          autoComplete='current-password'
          required
          {...inputProps}
          className={props.inputClassName}
        />
        <InputRightElement>
          <RMIconButton
            className={props.className}
            variant='text'
            aria-label={isOpen ? 'Mask password' : 'Reveal password'}
            icon={isOpen ? HiEyeOff : HiEye}
            onClick={onClickReveal}
          />
        </InputRightElement>
      </InputGroup>
  )

  if (props.noControl) {
    return content
  } 

  return (
    <FormControl isInvalid={props.passwordError}>
      <FormLabel className={props.labelClassName} htmlFor='password'>Password</FormLabel>
      {content}
      <FormErrorMessage className={props.errorMessage}>{props.passwordError}</FormErrorMessage>
    </FormControl>
  )
})

export default PasswordControl
