// Bounded HTTP requests for small, non-streaming responses. Consume the body in
// read() so the same deadline covers connection, headers and body delivery.
(function () {
  if (window.openVibelyHTTP) return;
  const transient = new Set([408, 500, 502, 503, 504, 529]);
  const timeout = () => new DOMException("Request timed out", "TimeoutError");

  function retryDelay(index, header) {
    const local = Math.min(30000, 1000 * 2 ** index) * (0.9 + Math.random() * 0.2);
    if (!header) return local;
    const minimum = /^\d+$/.test(header) ? Number(header) * 1000 : Date.parse(header) - Date.now();
    return Math.max(local, minimum || 0);
  }

  function wait(ms, signal) {
    return new Promise((resolve, reject) => {
      signal?.throwIfAborted();
      const timer = setTimeout(() => {
        signal?.removeEventListener("abort", abort);
        resolve();
      }, ms);
      function abort() {
        clearTimeout(timer);
        reject(signal.reason);
      }
      signal?.addEventListener("abort", abort, {once: true});
    });
  }

  // Pass a URL and fetch options. Only opt into replay for operations that are
  // safe to repeat with the same body. Never replay a streaming request body.
  window.openVibelyHTTP = async function (url, {
    signal, timeoutMs = 10000, deadlineMs = 45000, maxRetries = 6,
    allowReplay = false, read = response => response.text(), readError, ...init
  } = {}) {
    // Request objects can carry a method or body hidden from the replay check.
    if (typeof url !== "string" && !(url instanceof URL)) throw new TypeError("Expected a URL");
    const method = (init.method || "GET").toUpperCase();
    const replay = (method === "GET" || method === "HEAD" || allowReplay) && !init.body?.getReader;
    const deadline = performance.now() + deadlineMs;
    for (let index = 0; ; index++) {
      signal?.throwIfAborted();
      const remaining = deadline - performance.now();
      if (remaining <= 0) throw timeout();
      const controller = new AbortController();
      const cancel = () => controller.abort(signal.reason);
      signal?.addEventListener("abort", cancel, {once: true});
      const timer = setTimeout(() => controller.abort(timeout()), Math.min(remaining, timeoutMs));
      let response, delay;
      try {
        // Some desktop transports don't settle fetch immediately after abort.
        const aborted = new Promise((_, reject) => {
          controller.signal.addEventListener("abort", () => reject(controller.signal.reason), {once: true});
        });
        response = await Promise.race([fetch(url, {...init, signal: controller.signal}), aborted]);
        if (!response.ok) {
          if (readError) throw await Promise.race([readError(response), aborted]);
          throw Error(`HTTP ${response.status}`);
        }
        return await Promise.race([read(response), aborted]);
      } catch (error) {
        signal?.throwIfAborted();
        const retryable = response && !response.ok ? transient.has(response.status) :
          error instanceof TypeError || error?.name === "TimeoutError" || error?.name === "NetworkError" || error?.retryable === true;
        delay = retryDelay(index, response?.headers?.get("Retry-After"));
        response?.body?.cancel().catch(() => {});
        if (!replay || !retryable || index >= maxRetries || delay > 120000 || delay >= deadline - performance.now()) {
          throw error;
        }
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener("abort", cancel);
      }
      await wait(delay, signal);
    }
  };
})();
