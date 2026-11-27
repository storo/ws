import { useQuery } from '../framework';
export function A() { const q = useQuery('x'); return q.data; }
