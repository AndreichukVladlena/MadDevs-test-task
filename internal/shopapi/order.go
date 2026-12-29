package shopapi

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func invalidNameRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) ||
		r == '\u2028' || r == '\u2029' || r == utf8.RuneError
}

func visibleNameRune(r rune) bool {
	// Пробел Брайля и заполнители хангыль выглядят пустыми даже в категориях S и L.
	if r == '\u2800' || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) {
		return false
	}
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
}

func (a *api) createOrder(w http.ResponseWriter, r *http.Request) {
	key, ok := commandKey(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	fields, ok := objectFields(body, "name", "price")
	var name, price string
	if err != nil || !ok || !decodeField(fields, "name", &name) || !decodeField(fields, "price", &price) {
		writeError(w, 400, "invalid_request")
		return
	}
	trimmed := strings.TrimFunc(name, func(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' })
	if utf8.RuneCountInString(trimmed) > 120 || strings.IndexFunc(name, invalidNameRune) >= 0 ||
		strings.IndexFunc(trimmed, visibleNameRune) < 0 {
		writeError(w, 422, "invalid_name")
		return
	}
	cents, ok := parseAmount(price)
	if !ok {
		writeError(w, 422, "invalid_amount")
		return
	}
	order, created, err := a.commands.CreateOrder(r.Context(), a.config.OwnerID, key, trimmed, cents)
	if err != nil {
		writeCommandError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, orderView{
		ID: order.ID, Number: order.Number, Name: order.Name, Status: order.Status,
		PriceCents: strconv.FormatInt(order.PriceCents, 10), Currency: shopCurrency,
	})
}
