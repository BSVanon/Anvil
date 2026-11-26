package api

// paymentMethods reports the payment schemes this server advertises.
func (s *Server) paymentMethods() []string {
	return []string{"BRC-121", "X-Bsv-Payment"}
}
