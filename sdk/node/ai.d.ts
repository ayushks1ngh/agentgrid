import type { AgentClient } from './agent.js';
export interface AgentTool { name: string; description: string; parameters: Record<string, unknown>; execute(args: any): Promise<unknown>; }
/** The tools as plain objects: name, description, JSON Schema parameters and execute. */
export function agentTools(client: AgentClient): AgentTool[];
/** Vercel AI SDK tools. Pass { tool, jsonSchema } from 'ai'. */
export function vercelTools(client: AgentClient, helpers: { tool: (t: any) => any; jsonSchema: (s: any) => any }): Record<string, any>;
/** LangChain.js tools. Pass { tool } from '@langchain/core/tools'. */
export function langchainTools(client: AgentClient, helpers: { tool: (fn: (args: any) => Promise<string>, o: { name: string; description: string; schema: any }) => any }): any[];
