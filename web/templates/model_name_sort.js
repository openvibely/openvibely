function modelNameParts(label) {
  const normalized = label.toLowerCase()
    .replace(/[０-９．]/g, character => character.normalize('NFKC'));
  // Claude display names put the family before the version. Compare a
  // version-first key so newer releases precede older ones across families.
  // Also accept model IDs, without treating their date suffix as a version.
  const claude = normalized.replace(
    /^claude[ -]+([a-z]+)[ -]+(\d+(?:\.\d+)*(?:-\d{1,2}(?!\d))?)(.*)$/,
    (_, family, version, suffix) => `claude ${version.replace('-', '.')} ${family}${suffix}`,
  ).replace(
    // Older Claude IDs put the version before the family (claude-3-7-sonnet).
    /^claude[ -]+(\d+(?:\.\d+)*(?:-\d{1,2}(?!\d))?)[ -]+([a-z]+)(.*)$/,
    (_, version, family, suffix) => `claude ${version.replace('-', '.')} ${family}${suffix}`,
  );
  return claude.match(/\d+(?:\.\d+)*|\D+/g) || [];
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
      const aParts = left[i].split('.').map(BigInt);
      const bParts = right[i].split('.').map(BigInt);
      for (let j = 0; j < Math.max(aParts.length, bParts.length); j++) {
        const aPart = aParts[j] ?? 0n;
        const bPart = bParts[j] ?? 0n;
        if (aPart !== bPart) return aPart > bPart ? -1 : 1;
      }
    } else {
      const order = left[i].localeCompare(right[i]);
      if (order) return order;
    }
  }
  return right.length - left.length || aLabel.localeCompare(bLabel) || aID.localeCompare(bID);
}
