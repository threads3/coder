const q=id=>document.getElementById(id);
let data=window.seed.slice();
function render(){
  q('rows').replaceChildren();
  const visible=data.filter(item=>!q('filter').value || q('filter').value===item.room);
  visible.forEach((item,i)=>{
    const row=q('rows').insertRow();
    row.dataset.id=item.id;
    for (const key of ['name','room','start','end','state']) row.insertCell().textContent=item[key];
    const btn=document.createElement('button');
    btn.className='cancel';btn.textContent='撤销';
    btn.onclick=()=>{data.splice(i,1);render()};
    row.insertCell().append(btn);
  });
  q('count').textContent='全部 '+data.length;
}
q('filter').onchange=render;
q('add').onclick=()=>{
  const item={id:'s'+(data.length+1),room:q('room').value,name:q('name').value,start:q('start').value,end:q('end').value,state:'确认'};
  if(data.some(x=>overlaps(x,item))) return;
  data.push(item);render();
};
render();
