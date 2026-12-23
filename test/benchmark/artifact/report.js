// Charts enhance the exact tables. Only plotting converts numbers to doubles.
for (const container of document.querySelectorAll('[data-plot]')) {
  const table = container.parentElement.querySelector('table');
  const rows = Array.from(table.tBodies[0].rows, row => Array.from(row.cells, cell => cell.textContent));
  const headers = Array.from(table.tHead.rows[0].cells, cell => cell.textContent);
  const type = container.dataset.plot;
  const line = type === 'line';
  const points = line ? rows.filter(row => Number.isFinite(+row[0])).sort((a, b) => a[0] - b[0]) : rows;
  const datasets = [];
  for (const column of line ? [1, 2] : [1]) {
    const values = points.map(row => Number.isFinite(+row[column]) ? +row[column] : null);
    if (values.every(value => value === null)) continue;
    const color = column === 1 ? '#1e40af' : '#b45309';
    datasets.push({
      label: headers[column],
      data: line ? values.map((y, i) => ({x: +points[i][0], y})) : values,
      borderColor: color, backgroundColor: color, borderWidth: 2,
      borderDash: column === 1 ? [] : [5, 4], pointStyle: column === 1 ? 'circle' : 'triangle',
      pointRadius: points.length > 100 ? 1 : 3, maxBarThickness: 38,
    });
  }
  if (!datasets.length) continue;
  container.hidden = false;
  new Chart(container.querySelector('canvas'), {
    type,
    data: {labels: line ? undefined : rows.map(row => row[0]), datasets},
    options: {
      animation: false, maintainAspectRatio: false,
      plugins: {legend: {labels: {usePointStyle: true, color: '#142747'}}},
      scales: {
        x: {type: line ? 'linear' : 'category', title: {display: line, text: headers[0]}, ticks: {maxTicksLimit: 6}},
        y: {beginAtZero: true, ticks: {maxTicksLimit: 5}},
      },
    },
  });
}
