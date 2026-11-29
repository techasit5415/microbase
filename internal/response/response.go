package response

import "github.com/labstack/echo/v4"

type ErrorBody struct {
	Status  int            `json:"status"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
}

func OK(c echo.Context, data any) error {
	return c.JSON(200, data)
}

func Created(c echo.Context, data any) error {
	return c.JSON(201, data)
}

func Error(c echo.Context, status int, code, message string) error {
	return c.JSON(status, ErrorBody{
		Status:  status,
		Code:    code,
		Message: message,
		Data:    map[string]any{},
	})
}
