;(function () {
  if (window.ovPreferenceController) return;
  const scheduled = new Set();
  function flushAll() {
    for (const flush of scheduled) flush();
  }
  window.addEventListener('pagehide', flushAll);
  document.addEventListener('submit', flushAll, true);
  document.addEventListener('htmx:beforeHistorySave', flushAll);
  document.addEventListener('htmx:beforeRequest', event => {
    if (event.detail?.target?.id === 'main-content') flushAll();
  });

  // A scope may contain several forms. Coalesce by form and serialize writes
  // because each can also change the same remembered default for new tasks.
  window.ovPreferenceController = function (write, notify = () => {}) {
    const jobs = new Map(), saving = new Map(), failed = new Map();
    let timer, tail = Promise.resolve();
    function change(key, job) {
      failed.delete(key);
      const previous = jobs.get(key);
      if (previous) {
        Object.assign(previous, job);
        job = previous;
      } else {
        job.promise = new Promise((resolve, reject) => {
          job.resolve = resolve;
          job.reject = reject;
        });
        // Only callers with execution recovery need to await an individual job.
        job.promise.catch(() => {});
      }
      // Keep the most recently edited form last in the batch.
      jobs.delete(key);
      jobs.set(key, job);
      clearTimeout(timer);
      timer = setTimeout(flush, 320);
      scheduled.add(flush);
      notify('change', job);
      return job;
    }
    function flush() {
      scheduled.delete(flush);
      clearTimeout(timer);
      for (const [key, job] of jobs) {
        saving.set(key, job);
        tail = tail.then(async () => {
          let error;
          try {
            await write(job);
            job.resolve();
          } catch (err) {
            error = err;
            job.reject(err);
          }
          if (saving.get(key) !== job) return;
          saving.delete(key);
          if (jobs.has(key)) return;
          if (error) failed.set(key, job);
          if (error && !error.toastOnly && job.errorMessage !== false)
            window.showToast?.(job.errorMessage || error.message, 'failed');
          notify(error ? 'error' : 'saved', job, error);
        });
      }
      jobs.clear();
      return tail;
    }
    return {change, flush, jobs, saving, pending: key => jobs.get(key) || saving.get(key) || failed.get(key)};
  };
})();
