const assert = require('node:assert/strict');
const {overlaps} = require('./core');
const slot = (room,start,end) => ({room,start,end});
const a = slot('A','09:00','10:00');
assert.equal(overlaps(a,slot('A','10:00','11:00')),false);
assert.equal(overlaps(a,slot('B','09:00','10:00')),false);
assert.equal(overlaps(slot('A','08:30','09:30'),a),true);
console.log('Intervals passed');
