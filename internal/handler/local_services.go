package handler

// SetLocalServicesGate is configured before listeners or request handlers start.
func (h *Handler) SetLocalServicesGate(allowed func() bool) { h.localServicesAllowed = allowed }

// StartDynamicLocalChannels uses current instances, including channels configured
// after startup. Fixed channel instances are managed by the server controller.
func (h *Handler) StartDynamicLocalChannels() {
	h.telegramConfigMu.Lock()
	if h.telegramService != nil {
		h.telegramService.Start()
	}
	h.telegramConfigMu.Unlock()
}

func (h *Handler) StopDynamicLocalChannels() {
	h.telegramConfigMu.Lock()
	if h.telegramService != nil {
		h.telegramService.StopAndWait()
	}
	h.telegramConfigMu.Unlock()
}
