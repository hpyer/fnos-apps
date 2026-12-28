package dnsmasq

import "net/http"

// AppError carries an HTTP status code and user-facing error message.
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
