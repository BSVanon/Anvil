package netguard

import "net/http"

// PublicDo sends req on c, a client from PublicClient or Network.Client for
// Public, and returns an error that names no destination.
//
// http.Client.Do wraps every failure after the first RoundTrip in a
// *url.Error whose text holds the request's full URL, query included. A
// user-supplied URL (a push or relay endpoint) is a capability URL, so that
// text must never reach a log or a response. PublicDo returns the failure's
// class and fixed description only, which ErrorClass reads, and never a
// response alongside an error. Callers of a Public client use it instead of
// c.Do, and log a failure by ErrorClass(err) alone.
func PublicDo(c *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := c.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, publicError(err)
	}
	return resp, nil
}
