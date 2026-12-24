'use strict';
const {visible,fields} = require('./logic.js');
const assert = require('node:assert/strict');
const a = {id:'A',item:'小碗',createdAt:'2026-10-24T10:15:00Z',store:'南店',refundCents:99,state:'已退款'};
assert.deepEqual(visible([a],'北店',''),[]);
assert.equal(fields(a)[4],'0.99');
console.log('basic checks passed');
