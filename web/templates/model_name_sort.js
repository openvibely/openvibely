// Sort text alphabetically and numeric portions in descending version order.
function compareModelNames(aLabel, bLabel, aID, bID) {
  const left = aLabel.toLowerCase().match(/\d+(?:\.\d+)*|\D+/g) || [];
  const right = bLabel.toLowerCase().match(/\d+(?:\.\d+)*|\D+/g) || [];
  for (let i = 0; i < Math.min(left.length, right.length); i++) {
    if (left[i] === right[i]) continue;
    if (/^\d/.test(left[i]) && /^\d/.test(right[i])) {
      const aParts = left[i].split('.').map(Number);
      const bParts = right[i].split('.').map(Number);
      for (let j = 0; j < Math.max(aParts.length, bParts.length); j++) {
        const order = (bParts[j] || 0) - (aParts[j] || 0);
        if (order) return order;
      }
    } else {
      const order = left[i].localeCompare(right[i]);
      if (order) return order;
    }
  }
  return right.length - left.length || aLabel.localeCompare(bLabel) || aID.localeCompare(bID);
}
