import { createClient } from './client.mjs';
import { mount } from './view.mjs';

const demo = document.body.hasAttribute('data-peer-port') ? await import('/panel/session.mjs') : null;
const client = createClient({ fetch: demo?.sessionFetch });
client.subscribe(mount(document.getElementById('app'), client, demo));
const ticket = demo?.saved('buyer');
if (ticket) client.login(ticket);
