// Package jsonvalue converts values from decoded request objects.
package jsonvalue

import "fmt"

func Text(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}
