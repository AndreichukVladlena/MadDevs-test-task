import { createClient } from './client.mjs';
import { mount } from './view.mjs';

const client = createClient();
client.subscribe(mount(document.getElementById('app'), client));
