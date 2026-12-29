package clash

import "net/http"

// AppError represents a user-facing error with an associated HTTP status code.
type AppError struct {
	Message string
	Status  int
}

func (e *AppError) Error() string { return e.Message }

func fail(message string, status int) error {
	if status == 0 {
		status = http.StatusBadRequest
	}
	return &AppError{Message: message, Status: status}
}
