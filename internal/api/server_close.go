package api

// Close stops payment maintenance and closes payment-owned durable stores.
func (s *Server) Close() {
	if s != nil && s.paymentGate != nil {
		s.paymentGate.close()
	}
}
