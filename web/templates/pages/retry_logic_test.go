package pages

import "testing"

func TestBrowserLogic_RetryBackoffAndCancellation(t *testing.T) {
	runBrowserLogic(t, logicAsset(t, "retry.js"), `
const assert=(ok,reason)=>{if(!ok)throw Error(reason)};
let now=1000, nextID=0;
const jobs=new Map(), attempts=[];
Date.now=()=>now;
window.setTimeout=(fn,delay)=>{jobs.set(++nextID,{fn,delay});return nextID};
window.clearTimeout=id=>jobs.delete(id);
const retry=openVibelyRetry(attempt=>attempts.push(attempt),{initialDelay:100,maxDelay:250});
assert(retry.start() && !retry.start() && retry.active,'overlapping starts');
for(const delay of [100,200,250,250]){
 const old=attempts.at(-1);
 old.fail();old.fail();
 assert(!retry.active && !old.current() && !retry.start(),'retry already pending');
 assert(jobs.size===1 && retry.nextRetryAt===now+delay,'incorrect retry deadline');
 const job=jobs.get(nextID);
 assert(job.delay===delay,'incorrect timer delay');
 jobs.delete(nextID);now+=delay;job.fn();
 old.success();old.fail();
 assert(attempts.at(-1).current() && !jobs.size && retry.nextRetryAt===0,'stale callback affected new attempt');
}
attempts.at(-1).success();
assert(!retry.active && retry.start(),'restart after success');
attempts.at(-1).fail();
assert(retry.nextRetryAt===now+100,'success did not reset backoff');
retry.cancel();
assert(!jobs.size && !retry.nextRetryAt && retry.start(),'cancel did not release pending retry');
const last=attempts.at(-1);
retry.dispose();last.fail();
assert(!last.current() && !retry.start() && !jobs.size,'disposed operation restarted');
`)
}
