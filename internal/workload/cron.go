package workload

import (
	"github.com/kongshan4219/stackpier/internal/schedule"
	"strings"
)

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

// ParseCronToOnCalendar converts a five-field schedule into systemd expressions.
func ParseCronToOnCalendar(expr string) ([]string, error) {
	return schedule.ParseCronToOnCalendar(expr)
}
