function overlaps(a,b) {
  return a.start <= b.end && b.start <= a.end;
}
if (typeof module !== 'undefined') module.exports = {overlaps};
