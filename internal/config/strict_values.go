package config

// Settings that take only their own kind of value. The YAML decoder turns one
// kind into another, such as 2.5 into 2 and 2 into true, so these are checked
// before it gets to them. Their errors say what to do about the value.

import (
	stderrors "errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/go-viper/mapstructure/v2"
)

// MaxSlots is the highest `slots:` a host can have. It's far above what a
// machine can run at once, so a higher number is a mistake.
const MaxSlots = 1000

// slotsAdvice is what to do about a bad slots, to follow "In <file>, ".
const slotsAdvice = "set slots to how many runs may use the host at once, or remove it for one at a time."

// ValidSlots reports whether a host can have this many slots.
func ValidSlots(slots int) bool {
	return slots >= 1 && slots <= MaxSlots
}

// valueError is a setting whose value is of the wrong kind.
type valueError struct {
	problem string
	advice  string // what to do about it, to follow "In <file>, "
}

func (e *valueError) Error() string { return e.problem }

// decodeAdvice says what to do about the config at path, which couldn't be
// decoded because of err.
func decodeAdvice(err error, path string) string {
	var bad *valueError
	if stderrors.As(err, &bad) {
		return "In " + path + ", " + bad.advice
	}
	return "Check the YAML syntax in " + path + " - something's not parsing right."
}

// hostSlotsDecodeHook returns a decode hook that refuses a host whose slots isn't
// how many it can have. An explicit 0 is refused because other tools read it as
// "off" or "unlimited". It's checked here and not by ValidateGlobal, because
// commands that only look at hosts, such as rr ps, load the config and report slots
// without validating the rest.
func hostSlotsDecodeHook() mapstructure.DecodeHookFunc {
	return strictValueHook(reflect.TypeFor[Host](), "slots", isSlotCount,
		fmt.Sprintf("a whole number from 1 to %d", MaxSlots), slotsAdvice)
}

// taskExclusiveDecodeHook returns a decode hook that refuses a task whose
// exclusive isn't a boolean. Someone who writes 2 there wants something else
// than the whole host.
func taskExclusiveDecodeHook() mapstructure.DecodeHookFunc {
	return strictValueHook(reflect.TypeFor[TaskConfig](), "exclusive", isBoolean,
		"true or false", "set exclusive to true or false, or remove it.")
}

// taskExclusiveWithArgsDecodeHook is taskExclusiveDecodeHook for exclusive_with_args.
func taskExclusiveWithArgsDecodeHook() mapstructure.DecodeHookFunc {
	return strictValueHook(reflect.TypeFor[TaskConfig](), "exclusive_with_args", isBoolean,
		"true or false", "set exclusive_with_args to false to let runs with arguments share a host, or remove it.")
}

// strictValueHook returns a decode hook that refuses an owner whose setting key
// has a value that accepts doesn't take. wants and advice are for the error,
// which is a *valueError.
func strictValueHook(owner reflect.Type, key string, accepts func(value interface{}) bool, wants, advice string) mapstructure.DecodeHookFunc {
	return func(_ reflect.Type, to reflect.Type, data interface{}) (interface{}, error) {
		settings, ok := data.(map[string]interface{})
		if !ok || to != owner {
			return data, nil
		}
		for name, value := range settings {
			if !strings.EqualFold(name, key) || accepts(value) { // the decoder ignores case too
				continue
			}
			if text, ok := value.(string); ok {
				value = strconv.Quote(text)
			}
			return nil, &valueError{problem: fmt.Sprintf("%s is %v, but it needs to be %s", key, value, wants), advice: advice}
		}
		return data, nil
	}
}

// isSlotCount reports whether a YAML value is a whole number that ValidSlots takes,
// quoted or not. Nil is an unset value, and passes.
func isSlotCount(value interface{}) bool {
	switch v := value.(type) {
	case nil:
		return true
	case int:
		return ValidSlots(v)
	case float64:
		return v == float64(int(v)) && ValidSlots(int(v)) // not for .inf, or one too big for an int
	case string:
		slots, err := strconv.ParseInt(v, 0, 0)
		return err == nil && ValidSlots(int(slots))
	}
	return false
}

// isBoolean reports whether a YAML value is true or false, quoted or not. Nil
// is an unset value, and passes.
func isBoolean(value interface{}) bool {
	switch v := value.(type) {
	case nil, bool:
		return true
	case string:
		return strings.EqualFold(v, "true") || strings.EqualFold(v, "false")
	}
	return false
}
