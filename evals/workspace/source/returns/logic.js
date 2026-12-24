'use strict';
const headers = ['编号','日期','门店','商品','退款金额','状态'];
function dayOf(r) { return r.createdAt.slice(0,10); }
function visible(rows, store, day) { return rows.filter(r => (!store || store === r.store) && (!day || day === dayOf(r))); }
function fields(r) { return [r.id, dayOf(r),r.store,r.item,(r.refundCents/100).toFixed(2),r.state]; }
function csv(rows) {return [headers, ...rows.map(fields)].map(row => row.join(',')).join('\n');}
if(typeof module !== 'undefined')module.exports={dayOf,visible,fields,csv};
