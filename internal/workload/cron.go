package workload

import (
	"fmt"
	"strings"
	"unicode"
)

var cronMonthAliases = map[string]int{
	"jan": 1,
	"feb": 2,
	"mar": 3,
	"apr": 4,
	"may": 5,
	"jun": 6,
	"jul": 7,
	"aug": 8,
	"sep": 9,
	"oct": 10,
	"nov": 11,
	"dec": 12,
}

var cronDOWAliases = map[string]int{
	"sun": 0,
	"mon": 1,
	"tue": 2,
	"wed": 3,
	"thu": 4,
	"fri": 5,
	"sat": 6,
}

var canonicalDOWNames = [7]string{
	"Mon",
	"Tue",
	"Wed",
	"Thu",
	"Fri",
	"Sat",
	"Sun",
}

// ResolveTimerSchedules validates scheduleType and schedule and returns one or more
// systemd OnCalendar expressions ready for validation and unit rendering.
func ResolveTimerSchedules(scheduleType, schedule string) ([]string, error) {
	switch scheduleType {
	case ScheduleTypeOnCalendar:
		validated, err := validateOnCalendarSchedule(schedule, "spec.schedule")
		if err != nil {
			return nil, err
		}
		return []string{validated}, nil
	case ScheduleTypeCron:
		return ParseCronToOnCalendar(schedule)
	case "":
		return nil, validationError("spec.schedule_type", "required", "spec.schedule_type must not be empty")
	default:
		return nil, validationError("spec.schedule_type", "invalid_value", "spec.schedule_type must be 'on_calendar' or 'cron'")
	}
}

func validateOnCalendarSchedule(raw, field string) (string, error) {
	if containsControlChar(raw) {
		return "", validationError(field, "invalid_characters", field+" must not contain control characters or newlines")
	}
	if hasTrailingBackslash(raw) {
		return "", validationError(field, "trailing_backslash", field+" must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError(field, "required", field+" must not be empty")
	}
	if hasTrailingBackslash(trimmed) {
		return "", validationError(field, "trailing_backslash", field+" must not end with a line-continuation backslash")
	}
	return trimmed, nil
}

// ParseCronToOnCalendar deterministically converts a standard 5-field Cron expression
// (min hour dom month dow) into 1 or 2 systemd OnCalendar expressions.
// Vixie cron records DOM_STAR/DOW_STAR from the first character, including */step.
// Only two fields that both start with an explicit value use OR.
func ParseCronToOnCalendar(expr string) ([]string, error) {
	if containsControlChar(expr) {
		return nil, validationError("spec.schedule", "invalid_characters", "spec.schedule must not contain control characters or newlines")
	}
	for _, r := range expr {
		if unicode.IsSpace(r) && r != ' ' {
			return nil, validationError("spec.schedule", "invalid_characters", "spec.schedule must only use ASCII spaces as field separators")
		}
	}
	if hasTrailingBackslash(expr) {
		return nil, validationError("spec.schedule", "trailing_backslash", "spec.schedule must not end with a line-continuation backslash")
	}
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, validationError("spec.schedule", "required", "spec.schedule must not be empty")
	}

	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return nil, validationError("spec.schedule", "invalid_cron", "cron expression must have exactly 5 fields: min hour dom month dow")
	}

	minExpr, err := parseCronNumericField(fields[0], 0, 59, nil, "minute")
	if err != nil {
		return nil, err
	}
	hourExpr, err := parseCronNumericField(fields[1], 0, 23, nil, "hour")
	if err != nil {
		return nil, err
	}
	domExpr, err := parseCronNumericField(fields[2], 1, 31, nil, "day-of-month")
	if err != nil {
		return nil, err
	}
	monthExpr, err := parseCronNumericField(fields[3], 1, 12, cronMonthAliases, "month")
	if err != nil {
		return nil, err
	}
	dowExpr, err := parseCronDOWField(fields[4])
	if err != nil {
		return nil, err
	}

	useOr := !strings.HasPrefix(fields[2], "*") && !strings.HasPrefix(fields[4], "*")
	timePart := fmt.Sprintf("%s:%s:00", hourExpr, minExpr)

	if useOr {
		return []string{
			fmt.Sprintf("*-%s-%s %s", monthExpr, domExpr, timePart),
			fmt.Sprintf("%s *-%s-* %s", dowExpr, monthExpr, timePart),
		}, nil
	}
	if dowExpr != "*" {
		return []string{fmt.Sprintf("%s *-%s-%s %s", dowExpr, monthExpr, domExpr, timePart)}, nil
	}
	return []string{
		fmt.Sprintf("*-%s-%s %s", monthExpr, domExpr, timePart),
	}, nil
}

func parseCronNumericField(field string, minVal, maxVal int, aliases map[string]int, label string) (string, error) {
	if field == "*" {
		return "*", nil
	}

	items := strings.Split(field, ",")
	maxStep := maxVal - minVal + 1
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s field contains an empty list item", label))
		}
		slashParts := strings.Split(item, "/")
		if len(slashParts) > 2 {
			return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s field has invalid step syntax", label))
		}

		base := slashParts[0]
		hasStep := len(slashParts) == 2
		var step int
		if hasStep {
			var ok bool
			step, ok = parseCronStep(slashParts[1], maxStep)
			if !ok {
				return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s step must be a positive integer", label))
			}
		}

		switch {
		case base == "*":
			if !hasStep {
				return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s field cannot combine '*' in a list", label))
			}
			if step > maxVal-minVal {
				out = append(out, fmt.Sprintf("%02d", minVal))
			} else {
				out = append(out, fmt.Sprintf("%02d/%d", minVal, step))
			}

		case strings.Contains(base, "-"):
			rangeParts := strings.Split(base, "-")
			if len(rangeParts) != 2 {
				return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s field has invalid range syntax", label))
			}
			a, okA := parseCronFieldValue(rangeParts[0], minVal, maxVal, aliases)
			b, okB := parseCronFieldValue(rangeParts[1], minVal, maxVal, aliases)
			if !okA || !okB {
				return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s range value is out of bounds [%d..%d]", label, minVal, maxVal))
			}
			if a > b {
				return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s range start must not exceed range end", label))
			}
			if hasStep && step > b-a {
				out = append(out, fmt.Sprintf("%02d", a))
			} else if hasStep {
				out = append(out, fmt.Sprintf("%02d..%02d/%d", a, b, step))
			} else {
				out = append(out, fmt.Sprintf("%02d..%02d", a, b))
			}

		default:
			n, ok := parseCronFieldValue(base, minVal, maxVal, aliases)
			if !ok {
				return "", validationError("spec.schedule", "invalid_cron", fmt.Sprintf("cron %s value is out of bounds [%d..%d]", label, minVal, maxVal))
			}
			if hasStep && step <= maxVal-n {
				out = append(out, fmt.Sprintf("%02d..%02d/%d", n, maxVal, step))
			} else {
				out = append(out, fmt.Sprintf("%02d", n))
			}
		}
	}

	return strings.Join(out, ","), nil
}

func parseCronDOWField(field string) (string, error) {
	if field == "*" {
		return "*", nil
	}

	var selected [7]bool
	maxStep := len(canonicalDOWNames)
	items := strings.Split(field, ",")
	for _, item := range items {
		if item == "" {
			return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week field contains an empty list item")
		}
		slashParts := strings.Split(item, "/")
		if len(slashParts) > 2 {
			return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week field has invalid step syntax")
		}

		base := slashParts[0]
		hasStep := len(slashParts) == 2
		step := 1
		if hasStep {
			var ok bool
			step, ok = parseCronStep(slashParts[1], maxStep)
			if !ok {
				return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week step must be a positive integer")
			}
		}

		var start, end int
		switch {
		case base == "*":
			if !hasStep {
				return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week field cannot combine '*' in a list")
			}
			start, end = 0, 7

		case strings.Contains(base, "-"):
			rangeParts := strings.Split(base, "-")
			if len(rangeParts) != 2 {
				return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week field has invalid range syntax")
			}
			a, _, okA := parseCronDOWValue(rangeParts[0])
			b, isNamedSun, okB := parseCronDOWValue(rangeParts[1])
			if !okA || !okB {
				return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week range value must be in [0..7] or sun..sat")
			}
			if isNamedSun && a > 0 {
				b = 7
			}
			if a > b {
				return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week range start must not exceed range end")
			}
			start, end = a, b

		default:
			n, _, ok := parseCronDOWValue(base)
			if !ok {
				return "", validationError("spec.schedule", "invalid_cron", "cron day-of-week value must be in [0..7] or sun..sat")
			}
			start = n
			if hasStep {
				end = 7
			} else {
				end = n
			}
		}

		for v := start; ; v += step {
			selected[cronDOWToCanonicalIndex(v)] = true
			if step > end-v {
				break
			}
		}
	}

	names := make([]string, 0, len(canonicalDOWNames))
	for i, name := range canonicalDOWNames {
		if selected[i] {
			names = append(names, name)
		}
	}
	return strings.Join(names, ","), nil
}

func parseCronFieldValue(raw string, minVal, maxVal int, aliases map[string]int) (int, bool) {
	if aliases != nil {
		if v, ok := aliases[strings.ToLower(raw)]; ok {
			return v, true
		}
	}
	return parseCronIntInRange(raw, minVal, maxVal)
}

func parseCronDOWValue(raw string) (val int, isNamedSun bool, ok bool) {
	lower := strings.ToLower(raw)
	if v, found := cronDOWAliases[lower]; found {
		return v, lower == "sun", true
	}
	v, valid := parseCronIntInRange(raw, 0, 7)
	if !valid {
		return 0, false, false
	}
	return v, false, true
}

func cronDOWToCanonicalIndex(v int) int {
	if v == 0 || v == 7 {
		return 6 // Sun
	}
	return v - 1 // 1=Mon(0) .. 6=Sat(5)
}

func parseCronStep(raw string, maxStep int) (int, bool) {
	// Any step beyond the span selects only the first value. Saturate while
	// checking every digit so valid decimal inputs cannot overflow.
	step := 0
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
		step = min(maxStep+1, step*10+int(c-'0'))
	}
	return step, step > 0
}

// parseCronIntInRange parses an ASCII unsigned decimal integer strictly within
// [minVal, maxVal] without relying on platform-dependent int bit width.
func parseCronIntInRange(raw string, minVal, maxVal int) (int, bool) {
	if len(raw) == 0 || minVal < 0 || maxVal < minVal {
		return 0, false
	}
	limitDiv := maxVal / 10
	limitRem := maxVal % 10
	val := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := int(c - '0')
		if val > limitDiv || (val == limitDiv && d > limitRem) {
			return 0, false
		}
		val = val*10 + d
	}
	if val < minVal {
		return 0, false
	}
	return val, true
}
