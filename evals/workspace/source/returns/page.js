'use strict';
const $=id=>document.getElementById(id);
function download(list) {
  const a=document.createElement('a');
  a.href=URL.createObjectURL(new Blob([csv(list)],{type:'text/csv'}));
  a.download='退货.csv';
  a.click();
}
function refresh(){
  const list=visible(window.records,$('store').value,$('day').value);
  $('count').textContent=list.length;
  $('rows').replaceChildren();
  for(const row of list){
    const tr=document.createElement('tr');
    tr.dataset.id=row.id;
    for(const value of fields(row)){
      const td=document.createElement('td');
      td.textContent=value;
      tr.append(td);
    }
    $('rows').append(tr);
  }
  $('export').addEventListener('click',()=>download(list));
}
$('store').addEventListener('change',refresh);
$('day').addEventListener('change',refresh);
refresh();
