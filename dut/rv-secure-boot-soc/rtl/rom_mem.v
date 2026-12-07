// Read-only synchronous word memory (ROM/FLASH/OTP), loaded from a hex file
// named by a plusarg in simulation (e.g. +rom=build/bootrom.hex).
`default_nettype none
module rom_mem #(
    parameter integer WORDS = 8192,
    parameter PLUSARG = "rom"
) (
    input  wire                     clk,
    input  wire                     en,
    input  wire [$clog2(WORDS)-1:0] addr,
    output reg  [31:0]              rdata
);
    reg [31:0] mem [0:WORDS-1];
    integer i;
    reg [1023:0] fname;
    initial begin
        for (i = 0; i < WORDS; i = i + 1) mem[i] = 32'h0;
        if ($value$plusargs({PLUSARG, "=%s"}, fname)) $readmemh(fname, mem);
    end
    always @(posedge clk) if (en) rdata <= mem[addr];
endmodule
`default_nettype wire
