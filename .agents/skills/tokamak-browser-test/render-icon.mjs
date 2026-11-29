import puppeteer from 'puppeteer-core';
import fs from 'fs';
const svg = fs.readFileSync(process.argv[2], 'utf-8');
const targets = JSON.parse(process.argv[3]); // [[size, outPath], ...]
const browser = await puppeteer.connect({ browserURL: 'http://127.0.0.1:9222' });
const page = await browser.newPage();
for (const [size, out] of targets) {
  await page.setViewport({ width: size, height: size, deviceScaleFactor: 1 });
  await page.setContent(`<body style="margin:0;width:${size}px;height:${size}px">
    <div style="width:${size}px;height:${size}px;display:flex;align-items:center;justify-content:center">
      ${svg.replace(/width="\d+"/, `width="${size}"`).replace(/height="\d+"/, `height="${size}"`)}
    </div></body>`);
  await new Promise(r => setTimeout(r, 400));
  await page.screenshot({ path: out, omitBackground: true });
  console.log('wrote', out, size + 'x' + size);
}
await page.close();
await browser.disconnect();
