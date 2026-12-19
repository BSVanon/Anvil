package sidecar

import (
	"net/http"
	"strconv"
)

// HeaderPrice is how a pricing=sidecar side-car names a request's price: on
// a 402 answer to the node's unpaid forward, the satoshis the request costs,
// in canonical decimal (digits only, no sign, no leading zero), from 1 to the
// entry's max_price_sats. It is a response header from the side-car to the
// node only: the response header allowlist never copies it to the client.
//
// The node then answers the client with its standard 402 challenge for that
// price and binds it to the quoted request. The paid retry's method, target,
// forwarded client headers and body are byte-identical to those quoted. The
// node forwards it once with Accepted=true and the payment's txid. The side-car
// should still verify X-Anvil-Sidecar-Satoshis-Paid before doing paid work.
//
// A side-car must be idempotent on the payment txid. The node forwards a
// given accepted payment once, but a side-car that keys its work by txid
// stays correct if an answer is lost after the work was done.
const HeaderPrice = HeaderPrefix + "Price"

// quote reads a pricing=sidecar entry's 402. With price set (Quote's unpaid
// forward) a single valid price header is stored in *price and nothing is
// written. Any other 402 (a paid forward's, no header, several headers, a
// price out of range or not canonical decimal) is the 502 of a side-car that
// failed: the side-car's 402 body is never shown to the client.
func quote(header http.Header, entry Entry, price *int64) *Failure {
	values := header.Values(HeaderPrice)
	if price == nil || len(values) != 1 {
		return Unavailable(http.StatusBadGateway)
	}
	sats, ok := ParsePrice(values[0], entry.MaxPriceSats)
	if !ok {
		return Unavailable(http.StatusBadGateway)
	}
	*price = sats
	return nil
}

// ParsePrice parses a canonical decimal price from 1 to max.
func ParsePrice(value string, max int64) (int64, bool) {
	if value == "" || len(value) > 10 || value[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	sats, err := strconv.ParseInt(value, 10, 64)
	if err != nil || sats < 1 || sats > max {
		return 0, false
	}
	return sats, true
}
