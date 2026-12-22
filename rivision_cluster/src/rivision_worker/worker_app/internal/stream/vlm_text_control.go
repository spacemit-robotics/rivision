/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    vlm_text_control.go
 * @Package   :    stream
 * @Brief     :    Strips control and zero-width characters from VLM descriptions.
 *------------------------------------------------------------------------------
 */
package stream

import "strings"

// stripControlChars removes control characters, DEL and the zero-width
// characters that some VLM decoders emit. Newlines and tabs are preserved
// because they carry segmentation meaning for the description.
func stripControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\ufeff':
			return -1
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, s)
}
