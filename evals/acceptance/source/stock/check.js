'use strict';
const assert = require('node:assert/strict');
const plan = require('./plan');
const lots = [['C','north',7,'2026-12-08'],['B','west',3,'2026-12-03'],['A','west',1,'2026-12-03']]
  .map(([lot,warehouse,qty,expires]) => ({lot,warehouse,qty,expires,sku:'cup'}));
const before = JSON.stringify(lots);
const reserve = (id, qty) => ({id, type:'reserve', day:'2026-12-03', warehouse:'west', sku:'cup', qty});
const check = plan(lots, [reserve('x',5), reserve('x',1), reserve('y',3)]);
assert.deepEqual(check.results, [
  {id:'x', status:'shortage', picks:[]},
  {id:'x', status:'duplicate', picks:[]},
  {id:'y', status:'reserved', picks:[['A',1],['B',2]]},
]);
assert.deepEqual(check.lots.map(x => x.qty), [7,1,0]);
assert.equal(JSON.stringify(lots), before);
console.log('Stock checks passed');
