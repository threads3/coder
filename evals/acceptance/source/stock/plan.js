'use strict';
module.exports = function plan(lots, events) {
  const results = events.map(event => {
    let needed = event.qty;
    const picks = [];
    for (const row of lots) {
      if (row.sku !== event.sku || row.expires <= event.day || !needed) continue;
      const taken = Math.min(needed, row.qty);
      picks.push([row.lot, taken]);
      row.qty -= taken;
      needed -= taken;
    }
    return {id: event.id, status: needed ? 'shortage' : 'reserved', picks};
  });
  return {lots, results};
};
