function modelNameParts(label) {
  return label.toLowerCase()
    .replace(/[０-９．]/g, character => character.normalize('NFKC'))
    .match(/\d+(?:\.\d+)*|\D+/g) || [];
}

// Sort text alphabetically and numeric portions in descending version order.
function compareModelNames(aLabel, bLabel, aID, bID) {
  const left = modelNameParts(aLabel);
  const right = modelNameParts(bLabel);
  for (let i = 0; i < Math.min(left.length, right.length); i++) {
    if (left[i] === right[i]) continue;
    const aNumeric = /^\d/.test(left[i]);
    const bNumeric = /^\d/.test(right[i]);
    // A fixed order between token types keeps numeric and text comparisons consistent.
    if (aNumeric !== bNumeric) return aNumeric ? -1 : 1;
    if (aNumeric) {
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
